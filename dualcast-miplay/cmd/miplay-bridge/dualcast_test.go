package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestSavedMixerPersistsZeroAndMute(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MOCK_CARD", filepath.Join(dir, "hardware"))
	binary := filepath.Join(dir, "amixer")
	script := `#!/bin/sh
set -eu
level=60; flag=on
if [ -f "$MOCK_CARD" ]; then read -r level flag < "$MOCK_CARD"; fi
if [ "$4" = sset ]; then
    case "$6" in
        mute) flag=off ;;
        unmute) flag=on ;;
        *) level=${6%%%} ;;
    esac
    printf '%s %s\n' "$level" "$flag" > "$MOCK_CARD"
fi
printf 'Front Left: Playback %s [%s%%] [%s]\n' "$level" "$level" "$flag"
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	card := savedMixer{dir: dir, key: "0/0/Headphone", control: "Headphone", runner: binary}
	ctx := context.Background()
	if _, err := card.SetSystemPercent(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := card.SetSystemMute(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("MOCK_CARD"), []byte("75 on\n"), 0600); err != nil {
		t.Fatal(err)
	}
	newCard := savedMixer{dir: dir, key: card.key, control: card.control, runner: binary}
	newCard.restore(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	level, err := newCard.SystemVolume(ctx)
	if err != nil || level.Percent != 0 || !level.Muted {
		t.Fatalf("did not restore zero/mute: %#v %v", level, err)
	}
}

func TestDaslTaperedVolumeCurvePreservesHighEndResolution(t *testing.T) {
	if got := sliderToMixer(50); got != 80 {
		t.Fatalf("slider 50%% should map to raw 80 (-10 dB), got %d", got)
	}
	// High end 85..100 must not collapse 88..99 into 100.
	if sliderToMixer(88) >= 100 || sliderToMixer(93) >= 100 || sliderToMixer(96) >= 100 {
		t.Fatalf("high-end collapsed prematurely: 88->%d 93->%d 96->%d",
			sliderToMixer(88), sliderToMixer(93), sliderToMixer(96))
	}
	if sliderToMixer(100) != 100 || mixerToSlider(100) != 100 || sliderToMixer(0) != 0 || mixerToSlider(0) != 0 {
		t.Fatal("endpoints mismatch")
	}
	for _, p := range []int{0, 1, 3, 10, 25, 50, 75, 84, 90, 93, 97, 100} {
		rt := mixerToSlider(sliderToMixer(p))
		if rt < p-1 || rt > p+1 {
			t.Fatalf("round-trip drift too large for %d%%: raw=%d back=%d", p, sliderToMixer(p), rt)
		}
	}
}
