// Package lansync receives the PCM stream of 同频 C (LanSync) protocol v1.
package lansync

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

var ErrInvalidIP = errors.New("请输入有效的发送端 IPv4 地址")

type Status struct {
	State       string  `json:"state"`
	IP          string  `json:"ip,omitempty"`
	Connected   bool    `json:"connected"`
	Error       string  `json:"error,omitempty"`
	BufferMS    float64 `json:"buffer_ms"`
	RTTMS       float64 `json:"rtt_ms"`
	JitterMS    float64 `json:"jitter_ms"`
	ArrivalMS   float64 `json:"arrival_ms"`
	ALSAMS      float64 `json:"alsa_ms"`
	Calibration int     `json:"calibration_ms"`
	Transport   int     `json:"transport_bps"`
	Late        int     `json:"late_packets"`
	Gaps        int     `json:"gaps"`
	Underruns   int     `json:"underruns"`
}

type Receiver struct {
	ctx      context.Context
	logger   *slog.Logger
	device   string
	claim    func() error
	release  func()
	open     func(string) (pcm, error)
	op       sync.Mutex
	cancel   context.CancelFunc
	done     chan struct{}
	stopping bool
	status   atomic.Value
	adjust   atomic.Int32
}

func New(ctx context.Context, logger *slog.Logger, device string, claim func() error, release func()) *Receiver {
	r := &Receiver{ctx: ctx, logger: logger, device: device, claim: claim, release: release, open: openPCM}
	r.status.Store(Status{State: "idle"})
	return r
}

func (r *Receiver) Status() Status { return r.status.Load().(Status) }

func (r *Receiver) Connect(ctx context.Context, ip string) error {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || addr.IsLoopback() || !(addr.IsGlobalUnicast() || addr.IsLinkLocalUnicast()) {
		return ErrInvalidIP
	}
	r.op.Lock()
	defer r.op.Unlock()
	if r.Status().IP == ip && r.cancel != nil && !r.stopping {
		return nil
	}
	if err := r.stopLocked(ctx); err != nil {
		return err
	}
	session, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	r.cancel, r.done = cancel, done
	r.status.Store(Status{State: "connecting", IP: ip, Calibration: int(r.adjust.Load())})
	go func() {
		defer func() {
			r.status.Store(Status{State: "idle", Calibration: int(r.adjust.Load())})
			close(done)
		}()
		r.receive(session, ip)
	}()
	return nil
}

func (r *Receiver) Stop(ctx context.Context) error {
	r.op.Lock()
	defer r.op.Unlock()
	return r.stopLocked(ctx)
}

func (r *Receiver) stopLocked(ctx context.Context) error {
	if r.cancel != nil {
		r.stopping = true
		r.cancel()
		select {
		case <-r.done:
			r.cancel, r.done = nil, nil
			r.stopping = false
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.status.Store(Status{State: "idle", Calibration: int(r.adjust.Load())})
	return nil
}

func (r *Receiver) Calibrate(ms int) { r.adjust.Store(int32(ms)) }

func (r *Receiver) receive(ctx context.Context, ip string) {
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		start := time.Now()
		err := r.listen(ctx, ip)
		if ctx.Err() != nil {
			return
		}
		r.logger.Debug("LanSync stream disconnected", "ip", ip, "error", err)
		r.status.Store(Status{State: "reconnecting", IP: ip, Error: err.Error(), Calibration: int(r.adjust.Load())})
		if time.Since(start) > 5*time.Second {
			backoff = 500 * time.Millisecond
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
			backoff = min(backoff*2, 5*time.Second)
		case <-ctx.Done():
			timer.Stop()
		}
	}
}
