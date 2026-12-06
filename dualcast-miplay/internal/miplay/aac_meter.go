package miplay

import (
	"encoding/binary"
	"time"
)

// AACStats describes the ADTS stream carried in the incoming MPEG-TS.
type AACStats struct {
	SampleRate int   `json:"sample_rate"`
	Channels   int   `json:"channels,omitempty"`
	BitrateBps int64 `json:"bitrate_bps,omitempty"`
}

// aacMeter follows one ADTS audio PES stream without affecting playback.
// Its bitrate is measured against AAC media time, independent of TCP bursts.
type aacMeter struct {
	pid, counter   int
	selected       bool
	collecting     bool
	buffer         []byte
	stats          AACStats
	bytes, samples int64
	lastFrame      time.Time
}

var adtsRates = [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
var adtsChannels = [...]int{0, 1, 2, 3, 4, 5, 6, 8}

func (m *aacMeter) resetFrames() {
	m.collecting = false
	m.buffer = m.buffer[:0]
	m.stats = AACStats{}
	m.bytes, m.samples = 0, 0
	m.lastFrame = time.Time{}
}

func (m *aacMeter) observe(now time.Time, stream []byte) {
	if !m.lastFrame.IsZero() && now.Sub(m.lastFrame) > mediaRateExpiry {
		m.resetFrames()
		m.selected = false
	}
	for len(stream) >= mpegtsPacketSize {
		m.observePacket(now, stream[:mpegtsPacketSize])
		stream = stream[mpegtsPacketSize:]
	}
}

func (m *aacMeter) observePacket(now time.Time, packet []byte) {
	pid := int(binary.BigEndian.Uint16(packet[1:3]) & 0x1fff)
	if m.selected && pid != m.pid {
		return
	}
	if packet[1]&0x80 != 0 || packet[3]&0xc0 != 0 || packet[3]&0x10 == 0 {
		return
	}
	offset := 4
	if packet[3]&0x20 != 0 {
		offset += 1 + int(packet[4])
	}
	if offset >= len(packet) {
		return
	}
	payload := packet[offset:]
	start := packet[1]&0x40 != 0
	counter := int(packet[3] & 0x0f)
	if m.collecting {
		if counter == m.counter {
			return
		}
		if counter != (m.counter+1)&0x0f {
			m.resetFrames()
		}
	}
	m.counter = counter
	if start {
		if len(payload) < 9 || payload[0] != 0 || payload[1] != 0 ||
			payload[2] != 1 || payload[3]&0xe0 != 0xc0 || payload[6]&0xc0 != 0x80 {
			return
		}
		header := 9 + int(payload[8])
		if header > len(payload) {
			m.resetFrames()
			return
		}
		payload = payload[header:]
		m.pid, m.selected, m.collecting = pid, true, true
	}
	if !m.collecting {
		return
	}
	m.buffer = append(m.buffer, payload...)
	consumed := m.readFrames(now)
	copy(m.buffer, m.buffer[consumed:])
	m.buffer = m.buffer[:len(m.buffer)-consumed]
}

func (m *aacMeter) readFrames(now time.Time) int {
	offset := 0
	for len(m.buffer)-offset >= 7 {
		frame := m.buffer[offset:]
		rateIndex := int(frame[2] >> 2 & 0x0f)
		size := int(frame[3]&3)<<11 | int(frame[4])<<3 | int(frame[5]>>5)
		header := 7
		if frame[1]&1 == 0 {
			header = 9
		}
		if frame[0] != 0xff || frame[1]&0xf6 != 0xf0 || rateIndex >= len(adtsRates) || size <= header {
			m.resetFrames()
			m.selected = false
			return 0
		}
		if len(frame) < size {
			break
		}
		rate := adtsRates[rateIndex]
		channels := adtsChannels[(frame[2]&1)<<2|frame[3]>>6]
		if m.stats.SampleRate != rate || m.stats.Channels != channels {
			m.stats = AACStats{SampleRate: rate, Channels: channels}
			m.bytes, m.samples = 0, 0
		}
		m.lastFrame = now
		m.bytes += int64(size)
		m.samples += 1024 * (int64(frame[6]&3) + 1)
		if m.samples >= int64(rate) {
			m.stats.BitrateBps = m.bytes * 8 * int64(rate) / m.samples
			m.bytes, m.samples = 0, 0
		}
		offset += size
	}
	return offset
}
