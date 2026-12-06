package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/miplay-bridge/miplay-bridge/internal/config"
	"github.com/miplay-bridge/miplay-bridge/internal/dualcast"
	"github.com/miplay-bridge/miplay-bridge/internal/lansync"
	"github.com/miplay-bridge/miplay-bridge/internal/miplay"
	"github.com/miplay-bridge/miplay-bridge/internal/mix"
	"github.com/miplay-bridge/miplay-bridge/internal/output"
)

func configureDualcast(ctx context.Context, dir string, cfg config.Config, logger *slog.Logger,
	engine *output.Engine, receiver **miplay.Receiver, lanSync *lansync.Receiver) {
	engine.PrepareClaim = func(source output.Source) (func(), error) {
		unlock, err := dualcast.TryLock(dir)
		if err != nil {
			return nil, fmt.Errorf("handoff busy: %w", err)
		}
		ok := false
		defer func() {
			if !ok {
				unlock()
			}
		}()
		timeout, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		owner := engine.ActiveSource()
		if source == output.SourceLanSync {
			if owner != output.SourceIdle || airUsesOutput(dir) {
				return nil, output.ErrSourceBusy
			}
			ok = true
			return unlock, nil
		}
		if err := dualcast.CallAir(timeout, dir, "/interrupt", true); err != nil {
			return nil, err
		}
		switch {
		case owner == output.SourceLanSync:
			if err := lanSync.Stop(timeout); err != nil {
				return nil, err
			}
		case owner == output.SourceDLNA && source != owner:
			if err := engine.Stop(timeout); err != nil {
				return nil, err
			}
		case owner == output.SourceMiPlay && source != owner:
			if r := *receiver; r != nil {
				if _, err := r.Disconnect(); err != nil {
					return nil, err
				}
			}
		}
		ok = true
		return unlock, nil
	}
	// The app explicitly selects this control. Probe it on demand so a slow
	// ALSA enumeration at startup cannot disable volume for the whole run.
	control := cfg.VolumeControl
	if control == "" || control == "software" || strings.HasPrefix(control, "-") {
		return
	}
	m := &savedMixer{dir: dir, card: cfg.Card, control: control, runner: cfg.AmixerPath,
		key: fmt.Sprintf("%d/%d/%s", cfg.Card, cfg.PCMDevice, control)}
	engine.SetSystemMixer(m)
	logger.Info("dualcast protocol volume uses configured ALSA control", "volume_control", control, "card", cfg.Card)
	boot, cancel := context.WithTimeout(ctx, 2*time.Second)
	m.restore(boot, logger)
	cancel()
	go m.monitor(ctx, logger)
}

func airUsesOutput(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "air.json"))
	if os.IsNotExist(err) {
		return false
	}
	var air struct {
		Active bool `json:"active"`
	}
	return err != nil || json.Unmarshal(data, &air) != nil || air.Active
}

var levels = regexp.MustCompile(`Playback\s+([-0-9]+)\s+\[([0-9]+)%\](?:\s+\[[-+0-9.]+dB\])?\s*(?:\[(on|off)\])?`)

// Match Shairport Sync's "dasl_tapered" profile across the card's 50 dB range
// (0..100 raw steps = 0.5 dB/step): halving the slider lowers level by 10 dB
// while keeping fine resolution in the 80-100% range instead of collapsing
// 88-99% into 100%, and switching smoothly to linear below ~3.3%.
func sliderToMixer(percent int) int {
	if percent <= 0 {
		return 0
	}
	if percent >= 100 {
		return 100
	}
	taper := 100 + 20*math.Log2(float64(percent)/100)
	return int(math.Round(max(float64(percent), taper)))
}

func mixerToSlider(raw int) int {
	if raw <= 0 {
		return 0
	}
	if raw >= 100 {
		return 100
	}
	taperInv := 100 * math.Pow(2, float64(raw-100)/20)
	return int(math.Round(min(float64(raw), taperInv)))
}

type savedVolume struct {
	Key   string `json:"key"`
	Level int    `json:"level"`
	Muted bool   `json:"muted"`
}

type savedMixer struct {
	dir, control, runner, key string
	card                      int
	mu                        sync.Mutex
	last                      savedVolume
}

func (m *savedMixer) amixer(ctx context.Context, action string, values ...string) ([]byte, error) {
	args := []string{"-c", strconv.Itoa(m.card), "--", action, m.control}
	return exec.CommandContext(ctx, m.runner, append(args, values...)...).Output()
}

func (m *savedMixer) read(ctx context.Context) (mix.SystemState, error) {
	b, err := m.amixer(ctx, "sget")
	if err != nil {
		return mix.SystemState{}, err
	}
	matches := levels.FindAllStringSubmatch(string(b), -1)
	if len(matches) == 0 {
		return mix.SystemState{}, mix.ErrNoVolumeControl
	}
	s := mix.SystemState{Control: m.control, HasVolume: true, Muted: true}
	for _, v := range matches {
		raw, _ := strconv.Atoi(v[1])
		pct, _ := strconv.Atoi(v[2])
		s.Raw += raw
		s.Percent += pct
		s.HasSwitch = s.HasSwitch || v[3] != ""
		s.Muted = s.Muted && v[3] == "off"
	}
	s.Raw /= len(matches)
	s.Percent = (s.Percent + len(matches)/2) / len(matches)
	s.Percent = mixerToSlider(s.Percent)
	return s, nil
}

func (m *savedMixer) remember(s mix.SystemState) error {
	current := savedVolume{Key: m.key, Level: s.Percent, Muted: s.Muted}
	if current == m.last {
		return nil
	}
	b, err := json.Marshal(current)
	if err == nil {
		err = dualcast.Write(m.dir, "volume.json", b)
	}
	if err == nil {
		m.last = current
	}
	return err
}

func (m *savedMixer) SystemVolume(ctx context.Context) (mix.SystemState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.read(ctx)
}

func (m *savedMixer) SetSystemPercent(ctx context.Context, pct int) (mix.SystemState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pct = max(0, min(100, pct))
	if _, err := m.amixer(ctx, "sset", fmt.Sprintf("%d%%", sliderToMixer(pct))); err != nil {
		return mix.SystemState{}, err
	}
	s, err := m.read(ctx)
	if err == nil {
		_ = m.remember(s)
	}
	return s, err
}

func (m *savedMixer) SetSystemMute(ctx context.Context, mute bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	action := "unmute"
	if mute {
		action = "mute"
	}
	previous, err := m.read(ctx)
	if err != nil || !previous.HasSwitch {
		return err
	}
	if _, err := m.amixer(ctx, "sset", action); err != nil {
		return err
	}
	s, err := m.read(ctx)
	if err == nil {
		_ = m.remember(s)
	}
	return err
}

func (m *savedMixer) restore(ctx context.Context, logger *slog.Logger) {
	b, err := os.ReadFile(filepath.Join(m.dir, "volume.json"))
	if err != nil {
		return
	}
	var v savedVolume
	if json.Unmarshal(b, &v) != nil || v.Key != m.key || v.Level < 0 || v.Level > 100 {
		return
	}
	if v.Muted {
		_ = m.SetSystemMute(ctx, true)
	}
	if _, err := m.SetSystemPercent(ctx, v.Level); err != nil {
		logger.Warn("volume restore failed", "error", err)
		return
	}
	if !v.Muted {
		_ = m.SetSystemMute(ctx, false)
	}
}

func (m *savedMixer) monitor(ctx context.Context, logger *slog.Logger) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.mu.Lock()
		read, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		state, err := m.read(read)
		cancel()
		if err == nil {
			if err := m.remember(state); err != nil {
				logger.Debug("volume memory unavailable", "error", err)
			}
		}
		m.mu.Unlock()
	}
}
