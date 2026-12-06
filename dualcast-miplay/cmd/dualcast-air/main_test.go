package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestInterruptReleasesPlayingAndWarmDAC(t *testing.T) {
	for _, playing := range []bool{true, false} {
		name := "warm"
		if playing {
			name = "playing"
		}
		t.Run(name, func(t *testing.T) {
			proc := exec.Command("/bin/sh", "-c", "exec sleep 20")
			proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := proc.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(-proc.Process.Pid, syscall.SIGKILL) })
			w := worker{dir: t.TempDir(), child: proc, done: make(chan struct{}), dacHeld: !playing,
				current: playback{Name: "STANMORE IV", Mode: "airplay2", Active: playing}}
			go func() { _ = proc.Wait(); close(w.done) }()
			response := httptest.NewRecorder()
			w.handle(response, httptest.NewRequest(http.MethodPost, "/interrupt", nil))
			if response.Code != http.StatusNoContent || w.current.Active || w.dacHeld {
				t.Fatalf("handoff failed: %d", response.Code)
			}
			select {
			case <-w.done:
			default:
				t.Fatal("socket acknowledged before the audio worker exited")
			}
		})
	}
}

func TestMetadataIncludesCodecAndSender(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "events")
	events := `<item><type>636f7265</type><code>6d696e6d</code><length>4</length><data encoding="base64">VHJhY2s=</data></item>
<item><type>73736e63</type><code>736e616d</code><length>6</length><data encoding="base64">aVBob25l</data></item>
<item><type>73736e63</type><code>73647363</code><length>17</length><data encoding="base64">QUxBQy80ODAwMC9TMjQvMg==</data></item>`
	if err := os.WriteFile(file, []byte(events), 0600); err != nil {
		t.Fatal(err)
	}
	w := worker{dir: dir}
	w.readMetadata(file)
	if w.current.Title != "Track" || w.current.Sender != "iPhone" || w.current.Codec != "ALAC/48000/S24/2" {
		t.Fatalf("metadata lost: %#v", w.current)
	}
}

func TestMetadataRecoversAfterTruncatedFragment(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "events")
	events := `<item><type>636f7265</type><code>6d696e6d</code><data>TRUNCATED_WHEN_KILLED` +
		`<item><type>636f7265</type><code>6d696e6d</code><length>7</length><data encoding="base64">UmVjb3ZlZA==</data></item>` +
		`<item><type>broken&xml</item>` +
		`<item><type>73736e63</type><code>736e616d</code><length>6</length><data encoding="base64">aVBob25l</data></item>`
	if err := os.WriteFile(file, []byte(events), 0600); err != nil {
		t.Fatal(err)
	}
	w := worker{dir: dir}
	w.readMetadata(file)
	if w.current.Title != "Recoved" || w.current.Sender != "iPhone" {
		t.Fatalf("metadata reader did not recover after corruption: %#v", w.current)
	}
}

func TestPlaylistSeekPreservesConnectionUntilAudioResumes(t *testing.T) {
	w := worker{dir: t.TempDir(), current: playback{
		Name: "STANMORE IV", Mode: "airplay2", Active: true, Title: "Track", IP: "192.0.2.10",
	}}
	w.markPlayerEnded(time.Second)
	if !w.current.Active || !w.current.Buffering || w.current.Title != "Track" || w.current.IP == "" {
		t.Fatalf("cleared playback during a possible seek: %+v", w.current)
	}
	w.markAudioReady("")
	if !w.current.Buffering {
		t.Fatal("an old frame cleared the pending end")
	}
	if err := w.startSession(httptest.NewRequest(http.MethodPost, "/start", nil)); err != nil {
		t.Fatal(err)
	}
	w.markAudioReady("48000/S24_LE/2")
	if !w.current.Active || w.current.Buffering || w.current.Output != "48000/S24_LE/2" {
		t.Fatalf("did not resume safely: %+v", w.current)
	}
	w.clearPlayback()
}

func TestPlayerEndWithoutResumeClearsConnection(t *testing.T) {
	w := worker{dir: t.TempDir(), current: playback{Active: true, Title: "Track"}}
	w.markPlayerEnded(time.Millisecond)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		active := w.current.Active
		w.mu.Unlock()
		if !active {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("inactive player was not cleared")
}

func TestInterruptPrefersGracefulDropWithoutRestarting(t *testing.T) {
	proc := exec.Command("/bin/sh", "-c", "exec sleep 20")
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-proc.Process.Pid, syscall.SIGKILL) })
	dropped := false
	w := worker{
		dir:     t.TempDir(),
		child:   proc,
		done:    make(chan struct{}),
		dacHeld: true,
		current: playback{Name: "STANMORE IV", Mode: "airplay2", Active: true},
		gracefulDrop: func(_ context.Context, pid int) error {
			if pid != proc.Process.Pid {
				t.Errorf("unexpected pid %d != %d", pid, proc.Process.Pid)
			}
			dropped = true
			return nil
		},
	}
	go func() { _ = proc.Wait(); close(w.done) }()
	response := httptest.NewRecorder()
	w.handle(response, httptest.NewRequest(http.MethodPost, "/interrupt", nil))
	if !dropped || response.Code != http.StatusNoContent || w.current.Active || w.dacHeld {
		t.Fatalf("graceful drop failed: dropped=%v code=%d active=%v dacHeld=%v", dropped, response.Code, w.current.Active, w.dacHeld)
	}
	select {
	case <-w.done:
		t.Fatal("worker was killed even though graceful drop succeeded")
	default:
	}
}

func TestInterruptFallsBackToKillWhenGracefulDropFails(t *testing.T) {
	proc := exec.Command("/bin/sh", "-c", "exec sleep 20")
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-proc.Process.Pid, syscall.SIGKILL) })
	w := worker{
		dir:     t.TempDir(),
		child:   proc,
		done:    make(chan struct{}),
		dacHeld: true,
		current: playback{Name: "STANMORE IV", Mode: "airplay2", Active: true},
		gracefulDrop: func(context.Context, int) error {
			return errors.New("dbus timeout")
		},
	}
	go func() { _ = proc.Wait(); close(w.done) }()
	response := httptest.NewRecorder()
	w.handle(response, httptest.NewRequest(http.MethodPost, "/interrupt", nil))
	if response.Code != http.StatusNoContent || w.current.Active || w.dacHeld {
		t.Fatalf("fallback kill failed: code=%d active=%v dacHeld=%v", response.Code, w.current.Active, w.dacHeld)
	}
	select {
	case <-w.done:
	default:
		t.Fatal("worker did not exit after graceful drop fallback")
	}
}

func TestParseDefaultInterface(t *testing.T) {
	routes := `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
docker0	00000000	010011AC	0003	0	0	0	00000000	0	0	0
wlan0	00000000	0100000A	0003	0	0	600	00000000	0	0	0
end0-ovs	00000000	0100000A	0003	0	0	100	00000000	0	0	0
end0-ovs	0000000A	00000000	0001	0	0	100	000000FF	0	0	0
`
	if got := parseDefaultInterface(strings.NewReader(routes)); got != "end0-ovs" {
		t.Fatalf("expected end0-ovs, got %q", got)
	}
}

func TestProcHoldsPath(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pcmC0D0p")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	held, err := procHoldsPath(os.Getpid(), p)
	if err != nil || !held {
		_ = f.Close()
		t.Fatalf("expected open file to be detected as held: held=%v err=%v", held, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	held, err = procHoldsPath(os.Getpid(), p)
	if err != nil || held {
		t.Fatalf("expected closed file not to be held: held=%v err=%v", held, err)
	}
}
