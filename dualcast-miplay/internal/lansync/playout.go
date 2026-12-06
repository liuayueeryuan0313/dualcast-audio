package lansync

import (
	"errors"
	"math"
	"syscall"
)

type pcm interface {
	delay() (int, error)
	write(samples []int16) (int, error)
	start() error
	reset() error
	close()
}

type playout struct {
	device       pcm
	queue        []packet
	started      bool
	cursorValid  bool
	cursor       float64
	lastEnd      float64
	packetOffset int
	late         int
	gaps         int
	underruns    int
	alsaDelay    float64
	lastSeq      uint32
	seqValid     bool
	lastSample   [channels]int16
	needFadeIn   bool
}

func (p *playout) enqueue(pkt packet) error {
	if len(p.queue) >= maxQueue {
		if err := p.reset(); err != nil {
			return err
		}
		p.gaps++
	}
	p.queue = append(p.queue, pkt)
	return nil
}

func (p *playout) pop() {
	p.queue[0] = packet{}
	p.queue = p.queue[1:]
	p.packetOffset = 0
}

func (p *playout) reset() error {
	p.queue = nil
	p.packetOffset = 0
	p.resetTiming()
	if p.device != nil {
		return p.device.reset()
	}
	return nil
}

func (p *playout) resetTiming() {
	p.started = false
	p.cursorValid = false
	p.lastEnd = 0
	p.seqValid = false
	p.alsaDelay = 0
	p.lastSample = [channels]int16{}
	p.needFadeIn = false
}

// resampleStereo adjusts a packet by +/-1 frame using linear interpolation so
// crystal-clock drift between Windows and the USB DAC is absorbed smoothly
// without periodic clicks from dropped packets or zero-filled gaps.
func resampleStereo(src []int16, dstFrames int) []int16 {
	srcFrames := len(src) / channels
	if dstFrames <= 0 || srcFrames <= 0 || dstFrames == srcFrames {
		return src
	}
	dst := make([]int16, dstFrames*channels)
	if dstFrames == 1 || srcFrames == 1 {
		copy(dst, src[:min(len(dst), len(src))])
		return dst
	}
	scale := float64(srcFrames-1) / float64(dstFrames-1)
	for i := 0; i < dstFrames; i++ {
		pos := float64(i) * scale
		idx := int(pos)
		frac := pos - float64(idx)
		next := min(idx+1, srcFrames-1)
		for ch := 0; ch < channels; ch++ {
			a := float64(src[idx*channels+ch])
			b := float64(src[next*channels+ch])
			v := math.Round(a + (b-a)*frac)
			dst[i*channels+ch] = int16(max(-32768, min(32767, v)))
		}
	}
	return dst
}

// fillFadeOut writes silence of `frames` length, ramping smoothly from the
// previous audio sample to zero over up to 2 ms to prevent hard-edge clicks.
func (p *playout) fillFadeOut(dst []int16, frames int) []int16 {
	out := dst[:frames*channels]
	clear(out)
	if p.lastSample[0] == 0 && p.lastSample[1] == 0 {
		return out
	}
	ramp := min(frames, 2*framesPerMS)
	for i := 0; i < ramp; i++ {
		gain := float64(ramp-i) / float64(ramp+1)
		for ch := 0; ch < channels; ch++ {
			out[i*channels+ch] = int16(math.Round(float64(p.lastSample[ch]) * gain))
		}
	}
	if ramp < frames {
		p.lastSample = [channels]int16{}
	} else {
		p.lastSample[0] = out[(frames-1)*channels]
		p.lastSample[1] = out[(frames-1)*channels+1]
	}
	p.needFadeIn = true
	return out
}

func applyFadeIn(samples []int16) []int16 {
	frames := len(samples) / channels
	ramp := min(frames, framesPerMS)
	if ramp <= 0 {
		return samples
	}
	out := append([]int16(nil), samples...)
	for i := 0; i < ramp; i++ {
		gain := float64(i+1) / float64(ramp+1)
		for ch := 0; ch < channels; ch++ {
			out[i*channels+ch] = int16(math.Round(float64(out[i*channels+ch]) * gain))
		}
	}
	return out
}

func (p *playout) render(now, offset float64, calibration int) error {
	delay, err := p.device.delay()
	if err != nil {
		return p.handlePCMError(err)
	}
	p.alsaDelay = float64(delay) / framesPerMS
	tail := now + p.alsaDelay
	// Smooth period-sized jumps in ALSA's delay counter. The sample cursor
	// advances by the exact number of frames written, at the hardware rate.
	if p.cursorValid {
		if drift := tail - p.cursor; math.Abs(drift) > 2 {
			p.cursor += min(0.25, max(-0.25, drift))
		}
	} else {
		p.cursor = tail
		p.cursorValid = true
	}

	budget := framesAhead - delay
	var silence [framesAhead * channels]int16
	for budget > 0 {
		if len(p.queue) == 0 {
			// Once ALSA is running, bridge a short gap without stalling the clock.
			if p.started {
				_, err = p.write(p.fillFadeOut(silence[:], budget))
			}
			break
		}
		pkt := p.queue[0]
		desired := pkt.play - offset + float64(calibration)
		gapInSequence := p.packetOffset == 0 && p.seqValid && pkt.sequence != p.lastSeq+1
		if p.packetOffset == 0 {
			if gapInSequence {
				p.lastEnd = 0
				p.needFadeIn = true
			}
			// Keep consecutive packets contiguous and gently absorb crystal
			// drift by +/-1 frame (~0.2%) instead of triggering 2 ms jumps.
			if p.lastEnd != 0 {
				drift := desired - p.lastEnd
				absDrift := math.Abs(drift)
				if absDrift < 12 {
					frames := len(pkt.samples) / channels
					if frames >= 64 && absDrift >= 0.4 {
						adj := frames + 1
						if drift < 0 {
							adj = frames - 1
						}
						pkt.samples = resampleStereo(pkt.samples, adj)
						p.queue[0].samples = pkt.samples
					}
					pkt.play += p.lastEnd - desired
					desired = p.lastEnd
					p.queue[0].play = pkt.play
				}
			}
		}
		target := desired + float64(p.packetOffset)/framesPerMS
		frames := len(pkt.samples) / channels
		gap := int(math.Round((target - p.cursor) * framesPerMS))
		if gap <= -2*framesPerMS && p.packetOffset == 0 {
			p.late++
			if gapInSequence {
				p.gaps++
			}
			p.lastEnd = 0
			p.needFadeIn = true
			p.lastSeq, p.seqValid = pkt.sequence, true
			p.pop()
			continue
		}
		if !p.started && gap >= budget {
			// Wait until an audio packet can fit inside the real ALSA queue.
			p.cursorValid = false
			break
		}
		var samples []int16
		if gap > 0 {
			samples = p.fillFadeOut(silence[:], min(gap, budget))
		} else {
			samples = pkt.samples[p.packetOffset*channels : min(frames, p.packetOffset+budget)*channels]
			if p.needFadeIn && p.packetOffset == 0 {
				samples = applyFadeIn(samples)
			}
		}
		var wrote int
		wrote, err = p.write(samples)
		if err != nil || wrote == 0 {
			break
		}
		budget -= wrote
		if gap <= 0 {
			if gapInSequence {
				p.gaps++
			}
			if wrote > 0 {
				p.needFadeIn = false
				lastBase := (wrote - 1) * channels
				p.lastSample[0] = samples[lastBase]
				p.lastSample[1] = samples[lastBase+1]
			}
			p.lastSeq, p.seqValid = pkt.sequence, true
			p.packetOffset += wrote
			if p.packetOffset == frames {
				p.lastEnd = desired + float64(frames)/framesPerMS
				p.pop()
			}
		} else {
			// Rounding leaves the next tick within one sample of the target.
			p.lastEnd = 0
		}
	}
	return p.handlePCMError(err)
}

func (p *playout) write(samples []int16) (int, error) {
	wrote, err := p.device.write(samples)
	p.cursor += float64(wrote) / framesPerMS
	if err != nil || wrote == 0 || p.started {
		return wrote, err
	}
	if err := p.device.start(); err != nil {
		return wrote, err
	}
	p.started = true
	return wrote, nil
}

func (p *playout) handlePCMError(err error) error {
	if errors.Is(err, syscall.EPIPE) {
		p.underruns++
		p.resetTiming()
		// The prefix of a partly submitted packet disappeared with the
		// underrun. Avoid replaying it or submitting the remainder out of time.
		if p.packetOffset > 0 {
			p.pop()
		}
		return p.device.reset()
	}
	return err
}
