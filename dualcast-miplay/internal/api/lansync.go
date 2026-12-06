package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/miplay-bridge/miplay-bridge/internal/lansync"
)

func (s *Server) controlLanSync(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Action      string `json:"action"`
		IP          string `json:"ip"`
		Calibration *int   `json:"calibration_ms"`
	}
	if err := decodeBody(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "无效的同频操作", "invalid_request")
		return
	}
	var err error
	switch request.Action {
	case "connect":
		err = s.lanSync.Connect(r.Context(), strings.TrimSpace(request.IP))
	case "disconnect":
		err = s.lanSync.Stop(r.Context())
	case "calibrate":
		if request.Calibration == nil || *request.Calibration < -300 || *request.Calibration > 300 {
			writeError(w, http.StatusBadRequest, "同步微调范围为 -300 到 300 ms", "invalid_calibration")
			return
		}
		s.lanSync.Calibrate(*request.Calibration)
	default:
		writeError(w, http.StatusBadRequest, "无效的同频操作", "invalid_request")
		return
	}
	if errors.Is(err, lansync.ErrInvalidIP) {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_ip")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "同频接收正在切换，请重试", "service_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, s.lanSync.Status())
}
