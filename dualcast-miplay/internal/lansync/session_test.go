package lansync

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestPlayoutPreservesSamplesAndClearsOldEpoch(t *testing.T) {
	sink := &testPCM{}
	p := playout{device: sink}
	packet := packet{sequence: 10, play: 1010, samples: []int16{1234, -1234, 32767, -32768}}
	if err := p.enqueue(packet); err != nil {
		t.Fatal(err)
	}
	if err := p.render(990, 0, 0); err != nil || sink.started {
		t.Fatalf("early audio: started=%v, err=%v", sink.started, err)
	}
	if err := p.render(1000, 0, 0); err != nil {
		t.Fatal(err)
	}
	if !sink.started || sink.firstPCM != 480 || sink.samples[960] != 1234 ||
		sink.samples[961] != -1234 || sink.samples[962] != 32767 || sink.samples[963] != -32768 {
		t.Fatal("target playback time or PCM samples changed")
	}
	packet.play = 1550
	if err := p.enqueue(packet); err != nil {
		t.Fatal(err)
	}
	if err := p.reset(); err != nil || len(p.queue) != 0 || sink.started {
		t.Fatalf("reset left queued audio: queue=%d, started=%v, err=%v", len(p.queue), sink.started, err)
	}
	packet.play = 1000
	if err := p.enqueue(packet); err != nil {
		t.Fatal(err)
	}
	if err := p.render(1020, 0, 0); err != nil || p.late != 1 || sink.started {
		t.Fatalf("late packet reached ALSA: late=%d, started=%v, err=%v", p.late, sink.started, err)
	}
}

func TestPlayoutSmoothsClockDriftAndFadesSilence(t *testing.T) {
	sink := &testPCM{}
	p := playout{device: sink}
	// First 10 ms packet at play=1000
	s1 := make([]int16, 480*channels)
	for i := range s1 {
		s1[i] = 10000
	}
	// Second 10 ms packet drifted +1.0 ms (play=1011 instead of 1010)
	s2 := make([]int16, 480*channels)
	for i := range s2 {
		s2[i] = 10000
	}
	_ = p.enqueue(packet{sequence: 1, play: 1000, samples: s1})
	_ = p.enqueue(packet{sequence: 2, play: 1011, samples: s2})
	if err := p.render(1000, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := p.render(1010, 0, 0); err != nil {
		t.Fatal(err)
	}
	if p.late != 0 || p.gaps != 0 {
		t.Fatalf("small drift caused drop/gap: late=%d gaps=%d", p.late, p.gaps)
	}
	// Packet 1 (480 frames) + drifted Packet 2 (481 frames) = 961 frames of audio,
	// followed immediately by the 2 ms smooth fade-out tail to 0.
	tailStart := (480 + 481) * channels
	if len(sink.samples) <= tailStart+4 {
		t.Fatalf("expected fade-out tail after packet 2, total samples=%d", len(sink.samples))
	}
	tail := sink.samples[tailStart:]
	if tail[0] <= 0 || tail[0] >= 10000 || tail[len(tail)-1] != 0 {
		t.Fatalf("expected smooth fade-out tail, got first=%d last=%d", tail[0], tail[len(tail)-1])
	}
}

func TestConnectToSameSenderWhilePreviousDisconnectDrains(t *testing.T) {
	receiver := New(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), "hw:0,0", nil, nil)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	receiver.cancel = cancel
	receiver.done = make(chan struct{})
	receiver.status.Store(Status{State: "playing", IP: "192.0.2.1"})

	// The client has stopped waiting, but the old PCM session is still closing.
	ctx, expire := context.WithCancel(context.Background())
	expire()
	if err := receiver.Stop(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected stop to time out, got %v", err)
	}
	if err := receiver.Connect(ctx, "192.0.2.1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled session was mistaken for a running connection: %v", err)
	}
}

func TestStreamWaitsForCardAndReleasesAfterClosing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sender := httptest.NewServer(http.HandlerFunc(testSender))
	defer sender.Close()

	var busy atomic.Bool
	busy.Store(true)
	var attempts, opens, releases atomic.Int32
	var releasedBeforeClose atomic.Bool
	sink := &testPCM{}
	r := New(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), "hw:0,0",
		func() error {
			attempts.Add(1)
			if busy.Load() {
				return errors.New("another source owns the card")
			}
			return nil
		},
		func() {
			releasedBeforeClose.Store(!sink.closed)
			releases.Add(1)
		})
	r.open = func(string) (pcm, error) {
		opens.Add(1)
		return sink, nil
	}
	done := make(chan error, 1)
	go func() {
		done <- r.playStream(ctx, "192.0.2.1", "ws"+strings.TrimPrefix(sender.URL, "http")+"/audio")
	}()
	waitForState(t, r, "waiting_device")
	if attempts.Load() == 0 || opens.Load() != 0 {
		t.Fatal("receiver tried to open the busy sound card")
	}
	busy.Store(false)
	waitForState(t, r, "playing")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || opens.Load() != 1 || releases.Load() != 1 ||
			releasedBeforeClose.Load() || sink.firstPCM < 0 {
			t.Fatalf("unexpected terminal state: opens=%d, releases=%d, err=%v", opens.Load(), releases.Load(), err)
		}
	case <-time.After(time.Second):
		t.Fatal("disconnect did not release the sound card")
	}
}

func waitForState(t *testing.T, r *Receiver, state string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for r.Status().State != state {
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatalf("did not reach %s: %+v", state, r.Status())
		}
	}
}

func testSender(w http.ResponseWriter, request *http.Request) {
	conn, err := websocket.Accept(w, request, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	const offset, buffer = 30000, 50
	for _, text := range []string{
		`{"type":"hello","version":1,"rate":48000,"channels":2}`,
		`{"type":"reset","epoch":1,"latency":50,"speed":1}`,
	} {
		if conn.Write(ctx, websocket.MessageText, []byte(text)) != nil {
			return
		}
	}
	go func() {
		defer cancel()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			t1 := monoMS() + offset
			var m controlMessage
			if json.Unmarshal(raw, &m) == nil && m.Type == "sync" {
				m.T1, m.T2 = t1, monoMS()+offset
				wire, _ := json.Marshal(m)
				if conn.Write(ctx, websocket.MessageText, wire) != nil {
					return
				}
			}
		}
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for seq := uint32(0); ; seq++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			capture := monoMS() + offset
			wire := make([]byte, packetHeader+maxFrames*channels*2)
			copy(wire, "LSA1")
			binary.LittleEndian.PutUint32(wire[4:], seq)
			binary.LittleEndian.PutUint64(wire[8:], math.Float64bits(capture))
			binary.LittleEndian.PutUint64(wire[16:], math.Float64bits(capture+buffer))
			binary.LittleEndian.PutUint64(wire[24:], math.Float64bits(10))
			binary.LittleEndian.PutUint32(wire[32:], rate)
			binary.LittleEndian.PutUint16(wire[36:], maxFrames)
			wire[38], wire[39] = channels, 1
			for i := packetHeader; i < len(wire); i += 2 {
				binary.LittleEndian.PutUint16(wire[i:], 32767)
			}
			if conn.Write(ctx, websocket.MessageBinary, wire) != nil {
				return
			}
		}
	}
}

type testPCM struct {
	started  bool
	closed   bool
	samples  []int16
	firstPCM int
}

func (p *testPCM) delay() (int, error) { return 0, nil }
func (p *testPCM) start() error        { p.started = true; return nil }
func (p *testPCM) reset() error        { p.started = false; p.samples = nil; p.firstPCM = -1; return nil }
func (p *testPCM) close()              { p.closed = true }
func (p *testPCM) write(samples []int16) (int, error) {
	if len(p.samples) == 0 {
		p.firstPCM = -1
	}
	for i, sample := range samples {
		if sample != 0 && p.firstPCM == -1 {
			p.firstPCM = (len(p.samples) + i) / channels
		}
	}
	p.samples = append(p.samples, samples...)
	return len(samples) / channels, nil
}
