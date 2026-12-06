package dualcast

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type Settings struct {
	Name    string `json:"name"`
	AirMode string `json:"air_mode"`
}

func ReadSettings(dir string) Settings {
	s := Settings{Name: os.Getenv("SPEAKER_NAME"), AirMode: "airplay2"}
	if s.Name == "" {
		s.Name = "STANMORE IV"
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err == nil {
		var saved Settings
		if json.Unmarshal(data, &saved) == nil {
			if saved.Name != "" {
				s.Name = saved.Name
			}
			if saved.AirMode == "classic" {
				s.AirMode = "classic"
			}
		}
	}
	return s
}

func Write(dir, name string, b []byte) error {
	f, err := os.CreateTemp(dir, "."+name+"-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

func TryLock(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "handoff.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// CallAir uses a private Unix socket shared by the two containers.
func CallAir(ctx context.Context, dir, path string, optional bool) error {
	socket := filepath.Join(dir, "air.sock")
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://local"+path, nil)
	if err != nil {
		return err
	}
	res, err := (&http.Client{Timeout: 2600 * time.Millisecond, Transport: tr}).Do(req)
	if err != nil {
		if optional && (errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)) {
			return nil
		}
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return errors.New("AirPlay handoff was not acknowledged")
	}
	return nil
}
