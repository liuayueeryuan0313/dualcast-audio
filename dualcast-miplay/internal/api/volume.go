// Shortcut volume endpoint: a slider-level read/write that applies the same
// loudness curve as the console, so iOS Shortcuts and any HomeKit bridge can
// drive the speaker with one request.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/miplay-bridge/miplay-bridge/internal/dualcast"
)

// volumeRequest carries a slider percentage and/or a mute flag.
type volumeRequest struct {
	Volume *int  `json:"volume"`
	Mute   *bool `json:"mute"`
}

// volumeState reports the slider level and mute state.
func (s *Server) volumeState(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	percent, muted, err := s.engine.Volume(ctx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "硬件音量读取失败: "+err.Error(), "mixer_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "volume": percent, "muted": muted})
}

// volumeSet applies a slider percentage and/or a mute flag and mirrors the
// resulting level back to an active AirPlay 2 or MiPlay sender.
func (s *Server) volumeSet(w http.ResponseWriter, r *http.Request) {
	var request volumeRequest
	if err := decodeBody(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "JSON 解析失败: "+err.Error(), "invalid_request")
		return
	}
	if request.Volume == nil && request.Mute == nil {
		writeError(w, http.StatusBadRequest, "volume 或 mute 至少给一个", "invalid_request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	var (
		percent int
		muted   bool
		havePct bool
	)
	if request.Volume != nil {
		var err error
		percent, err = s.engine.SetVolume(ctx, *request.Volume)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "硬件音量写入失败: "+err.Error(), "mixer_unavailable")
			return
		}
		havePct = true
	}
	if request.Mute != nil {
		var err error
		muted, err = s.engine.SetMute(ctx, *request.Mute)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "静音写入失败: "+err.Error(), "mixer_unavailable")
			return
		}
	}
	if !havePct || request.Mute == nil {
		readPct, readMuted, err := s.engine.Volume(ctx)
		if err != nil {
			if !havePct {
				writeError(w, http.StatusServiceUnavailable, "硬件音量读取失败: "+err.Error(), "mixer_unavailable")
				return
			}
		} else {
			percent, muted = readPct, readMuted
		}
	}
	if request.Volume != nil {
		s.notifyActiveSourceVolume(percent)
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "volume": percent, "muted": muted})
}

func (s *Server) notifyActiveSourceVolume(level int) {
	if dir := os.Getenv("DUALCAST_STATE"); dir != "" {
		if data, err := os.ReadFile(filepath.Join(dir, "air.json")); err == nil {
			var air struct {
				Active bool   `json:"active"`
				Mode   string `json:"mode"`
				Stream string `json:"stream"`
			}
			if json.Unmarshal(data, &air) == nil && air.Active && air.Mode == "airplay2" && air.Stream != "Classic" {
				if err := dualcast.Write(dir, "air-volume-request", []byte(fmt.Sprintf("%d\n", level))); err != nil {
					s.logger.Debug("could not write AirPlay volume feedback", "error", err)
				}
				return
			}
		}
	}
	if s.miplay != nil && s.activeSource() == "miplay" {
		if err := s.miplay.NotifyVolume(); err != nil {
			s.logger.Debug("could not notify MiPlay sender of volume change", "error", err)
		}
	}
}
