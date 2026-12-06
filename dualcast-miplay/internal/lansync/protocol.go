package lansync

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"time"
)

const (
	rate         = 48000
	channels     = 2
	framesPerMS  = rate / 1000
	maxFrames    = 480
	maxQueue     = 700
	packetHeader = 40
	framesAhead  = 12 * framesPerMS
)

type packet struct {
	sequence uint32
	capture  float64
	play     float64
	samples  []int16
}

func decodePacket(wire []byte) (packet, error) {
	if len(wire) < packetHeader || string(wire[:4]) != "LSA1" ||
		binary.LittleEndian.Uint32(wire[32:]) != rate || wire[38] != channels || wire[39] != 1 {
		return packet{}, errors.New("unsupported LanSync audio packet")
	}
	frames := int(binary.LittleEndian.Uint16(wire[36:]))
	if frames < 1 || frames > maxFrames || len(wire) != packetHeader+frames*channels*2 {
		return packet{}, errors.New("invalid LanSync audio packet length")
	}
	capture := wireFloat(wire[8:])
	play := wireFloat(wire[16:])
	duration := wireFloat(wire[24:])
	if !finite(capture) || !finite(play) || !finite(duration) ||
		math.Abs(duration-float64(frames)/framesPerMS) > 0.000001 {
		return packet{}, errors.New("invalid LanSync audio timestamps")
	}
	samples := make([]int16, frames*channels)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(wire[packetHeader+2*i:]))
	}
	return packet{binary.LittleEndian.Uint32(wire[4:]), capture, play, samples}, nil
}

func wireFloat(data []byte) float64 {
	return math.Float64frombits(binary.LittleEndian.Uint64(data))
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

type clockSample struct{ at, rtt, offset float64 }

type streamClock struct {
	samples     []clockSample
	offset, rtt float64
}

func (c *streamClock) ready() bool { return len(c.samples) >= 6 }

// sample follows the browser's four timestamps, low-RTT median and slew.
// It reports an offset jump that requires discarding scheduled audio.
func (c *streamClock) sample(t0, t1, t2, t3 float64) bool {
	rtt := (t3 - t0) - (t2 - t1)
	if !finite(rtt) || !finite(t1) || t2 < t1 || t3 < t0 || rtt < 0 || rtt > 2000 {
		return false
	}
	wasReady := c.ready()
	for len(c.samples) > 0 && (t3-c.samples[0].at >= 30000 || len(c.samples) >= 48) {
		c.samples = c.samples[1:]
	}
	c.samples = append(c.samples, clockSample{t3, rtt, ((t1 - t0) + (t2 - t3)) / 2})
	best := slices.Clone(c.samples)
	slices.SortFunc(best, func(a, b clockSample) int {
		if a.rtt < b.rtt {
			return -1
		}
		if a.rtt > b.rtt {
			return 1
		}
		return 0
	})
	offsets := make([]float64, 0, 5)
	for _, sample := range best[:min(len(best), 5)] {
		offsets = append(offsets, sample.offset)
	}
	slices.Sort(offsets)
	estimate := offsets[len(offsets)/2]
	c.rtt = best[0].rtt
	jump := wasReady && math.Abs(estimate-c.offset) > 40
	if !wasReady || jump {
		c.offset = estimate
	} else {
		c.offset += min(0.25, max(-0.25, estimate-c.offset))
	}
	return jump
}

var monotonicStart = time.Now()

func monoMS() float64 { return float64(time.Since(monotonicStart)) / float64(time.Millisecond) }
