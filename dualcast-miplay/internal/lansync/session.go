package lansync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

type message struct {
	kind websocket.MessageType
	data []byte
	at   float64
	err  error
}

type controlMessage struct {
	Type     string  `json:"type"`
	Version  int     `json:"version"`
	Rate     int     `json:"rate"`
	Channels int     `json:"channels"`
	Latency  float64 `json:"latency"`
	T0       float64 `json:"t0"`
	T1       float64 `json:"t1"`
	T2       float64 `json:"t2"`
}

func (r *Receiver) listen(parent context.Context, ip string) error {
	endpoint := url.URL{Scheme: "ws", Host: ip + ":17890", Path: "/audio"}
	return r.playStream(parent, ip, endpoint.String())
}

func (r *Receiver) playStream(parent context.Context, ip, endpoint string) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	client := &http.Client{
		Timeout:       4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{},
	}
	defer client.CloseIdleConnections()
	conn, _, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		return fmt.Errorf("无法连接同频发送端，检查地址、发送端和 TCP 17890 端口")
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4096)
	inbox := make(chan message, 64)
	go readMessages(ctx, conn, inbox)
	go r.sendReports(ctx, conn, inbox)

	var clock streamClock
	var audio playout
	state := Status{State: "syncing", IP: ip, Calibration: int(r.adjust.Load())}
	now := monoMS()
	lastMessage, lastAudio, measuredAt := now, now, now
	lastClaim := -1000.0
	var wireBytes int
	var confirmedReset bool
	closeSound := func() {
		if audio.device != nil {
			audio.device.close()
			audio.device = nil
			audio.resetTiming()
			r.release()
		}
	}
	defer closeSound()
	tick := time.NewTicker(4 * time.Millisecond)
	defer tick.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case incoming := <-inbox:
			if incoming.err != nil {
				return incoming.err
			}
			lastMessage = incoming.at
			if incoming.kind == websocket.MessageText {
				var control controlMessage
				if err := json.Unmarshal(incoming.data, &control); err != nil {
					continue
				}
				switch control.Type {
				case "hello":
					if control.Version != 1 || control.Rate != rate || control.Channels != channels {
						return errors.New("同频发送端协议或 PCM 格式不兼容")
					}
					state.Connected = true
				case "sync":
					if clock.sample(control.T0, control.T1, control.T2, incoming.at) {
						if err := audio.reset(); err != nil {
							return err
						}
						state.State = "syncing"
					}
				case "reset":
					if !finite(control.Latency) || control.Latency < 20 || control.Latency > 5000 {
						return errors.New("同频发送端的缓冲设置无效")
					}
					state.BufferMS = control.Latency
					confirmedReset = true
					if err := audio.reset(); err != nil {
						return err
					}
					state.State = "syncing"
				}
				continue
			}
			if incoming.kind != websocket.MessageBinary || !state.Connected || !confirmedReset {
				continue
			}
			pkt, err := decodePacket(incoming.data)
			if err != nil {
				return err
			}
			wireBytes += len(incoming.data)
			lastAudio = incoming.at
			age := incoming.at + clock.offset - pkt.capture
			if !clock.ready() || age < -100 || age > 5000 || math.Abs(pkt.play-pkt.capture-state.BufferMS) > 0.01 {
				continue
			}
			if state.ArrivalMS != 0 {
				state.JitterMS = 0.97*state.JitterMS + 0.03*math.Abs(age-state.ArrivalMS)
			}
			state.ArrivalMS = age
			if err := audio.enqueue(pkt); err != nil {
				return err
			}
			if audio.device != nil {
				if err := audio.render(monoMS(), clock.offset, state.Calibration); err != nil {
					return fmt.Errorf("同频声卡输出失败: %w", err)
				}
				if audio.started && audio.seqValid {
					state.State = "playing"
				}
			}
		case <-tick.C:
			now = monoMS()
			if now-lastMessage > 5000 {
				return errors.New("同频发送端暂时没有响应")
			}
			if elapsed := now - measuredAt; elapsed >= 1000 {
				state.Transport = int(float64(wireBytes*8000) / elapsed)
				measuredAt, wireBytes = now, 0
			}
			state.RTTMS = clock.rtt
			if adjust := int(r.adjust.Load()); adjust != state.Calibration {
				state.Calibration = adjust
				if err := audio.reset(); err != nil {
					return err
				}
				state.State = "syncing"
			}
			if now-lastAudio > 2000 && len(audio.queue) == 0 {
				closeSound()
			}
			if audio.device == nil && clock.ready() {
				for len(audio.queue) > 0 &&
					audio.queue[0].play-clock.offset+float64(state.Calibration) < now-2 {
					audio.late++
					audio.pop()
				}
				if len(audio.queue) > 0 && now-lastClaim >= 400 {
					lastClaim = now
					if r.claim() == nil {
						audio.device, err = r.open(r.device)
						if err != nil {
							r.release()
							if !errors.Is(err, syscall.EBUSY) {
								return err
							}
						}
					}
				}
			}
			switch {
			case !state.Connected:
				state.State = "connecting"
			case !clock.ready() || !confirmedReset:
				state.State = "syncing"
			case now-lastAudio > 2000 && len(audio.queue) == 0:
				state.State = "waiting_audio"
			case audio.device == nil && len(audio.queue) > 0:
				state.State = "waiting_device"
			default:
				state.State = "buffering"
			}
			if audio.device != nil {
				if err := audio.render(monoMS(), clock.offset, state.Calibration); err != nil {
					return fmt.Errorf("同频声卡输出失败: %w", err)
				}
				if audio.started && audio.seqValid {
					state.State = "playing"
				}
			}
			state.Late, state.Gaps, state.Underruns = audio.late, audio.gaps, audio.underruns
			state.ALSAMS = audio.alsaDelay
			r.status.Store(state)
		}
	}
}

func publishMessage(ctx context.Context, inbox chan<- message, m message) {
	select {
	case inbox <- m:
	case <-ctx.Done():
	}
}

func readMessages(ctx context.Context, conn *websocket.Conn, inbox chan<- message) {
	for ctx.Err() == nil {
		kind, data, err := conn.Read(ctx)
		publishMessage(ctx, inbox, message{kind: kind, data: data, at: monoMS(), err: err})
		if err != nil {
			return
		}
	}
}

func (r *Receiver) sendReports(ctx context.Context, conn *websocket.Conn, inbox chan<- message) {
	write := func(data []byte) bool {
		deadline, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := conn.Write(deadline, websocket.MessageText, data); err != nil {
			publishMessage(ctx, inbox, message{err: err})
			return false
		}
		return true
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for count := 0; ; count++ {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if !write(fmt.Appendf(nil, `{"type":"sync","t0":%.6f}`, monoMS())) {
			return
		}
		interval := 25 * time.Millisecond
		if count >= 9 {
			s := r.Status()
			ready := 0
			if s.State == "playing" {
				ready = 1
			}
			report := fmt.Appendf(nil, `{"type":"report","ready":%d,"required":%.3f,"rtt":%.3f,"jitter":%.3f,"output":%.3f,"late":%d}`,
				ready, max(0, s.ArrivalMS)+s.ALSAMS+35, s.RTTMS, s.JitterMS, s.ALSAMS, s.Late)
			if !write(report) {
				return
			}
			interval = time.Second
		}
		timer.Reset(interval)
	}
}
