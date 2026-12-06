//go:build !linux || !cgo

package lansync

import "errors"

func openPCM(string) (pcm, error) { return nil, errors.New("LanSync playback requires ALSA") }
