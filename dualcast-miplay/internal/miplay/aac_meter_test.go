package miplay

import (
	"testing"
	"time"
)

func TestMediaRatesUseSeparateClocksAndExpire(t *testing.T) {
	const aacFrameSize = 200
	var session sessionRuntime
	now := time.Now()
	// 48 kHz stereo ADTS. Each frame crosses a TS packet boundary.
	frame := make([]byte, aacFrameSize)
	copy(frame, []byte{0xff, 0xf1, 0x4c, 0x80, aacFrameSize >> 3, 0x1f, 0xfc})
	pes := append([]byte{0, 0, 1, 0xc0, 0, 203, 0x80, 0, 0}, frame...)
	for i := 0; i <= 50; i++ {
		var stream []byte
		for j, data := range [][]byte{pes[:184], pes[184:]} {
			packet := make([]byte, mpegtsPacketSize)
			packet[0], packet[2], packet[3] = 0x47, 0x41, byte((i*2+j)&15)|0x10
			if j == 0 {
				packet[1] = 0x40
			}
			offset := len(packet) - len(data)
			if offset > 4 {
				packet[3] |= 0x20
				packet[4] = byte(offset - 5)
			}
			copy(packet[offset:], data)
			stream = append(stream, packet...)
		}
		session.addMedia(now.Add(time.Duration(i)*20*time.Millisecond), stream)
	}
	var got Status
	session.applyMediaStats(now.Add(time.Second), &got)
	if got.AAC == nil || got.AAC.SampleRate != 48000 || got.AAC.Channels != 2 ||
		got.AAC.BitrateBps != 75000 || got.TransportBps != 150400 {
		t.Fatalf("aac = %+v, TS bps = %d", got.AAC, got.TransportBps)
	}
	var expired Status
	session.applyMediaStats(now.Add(6*time.Second), &expired)
	if expired.AAC != nil || expired.TransportBps != 0 || expired.MediaFrames != 51 {
		t.Fatalf("expired status = %+v", expired)
	}
	session.setPaused(true)
	session.setPaused(false)
	var resumed Status
	session.applyMediaStats(now.Add(2*time.Second), &resumed)
	if resumed.AAC != nil || resumed.TransportBps != 0 {
		t.Fatalf("resumed status retained old samples: %+v", resumed)
	}
}
