package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/miplay-bridge/miplay-bridge/internal/dualcast"
)

type playback struct {
	Name       string `json:"name"`
	Mode       string `json:"mode"`
	Active     bool   `json:"active"`
	Title      string `json:"title,omitempty"`
	Artist     string `json:"artist,omitempty"`
	Album      string `json:"album,omitempty"`
	Sender     string `json:"sender,omitempty"`
	IP         string `json:"ip,omitempty"`
	Codec      string `json:"codec,omitempty"`
	Stream     string `json:"stream,omitempty"`
	Cover      string `json:"cover,omitempty"`
	Buffering  bool   `json:"buffering,omitempty"`
	Paused     bool   `json:"paused,omitempty"`
	Output     string `json:"output,omitempty"`
	BitrateBps uint64 `json:"bitrate_bps,omitempty"`
	BitrateAt  int64  `json:"bitrate_at_ms,omitempty"`
}

type worker struct {
	dir          string
	mu           sync.Mutex
	current      playback
	child        *exec.Cmd
	done         chan struct{}
	endTimer     *time.Timer
	dacHeld      bool
	dacReleaseAt time.Time
	gracefulDrop func(context.Context, int) error
}

func (w *worker) update(edit func(*playback)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	edit(&w.current)
	w.saveLocked()
}

func (w *worker) saveLocked() {
	data, err := json.Marshal(w.current)
	if err == nil {
		err = dualcast.Write(w.dir, "air.json", data)
	}
	if err != nil {
		log.Print("save AirPlay state: ", err)
	}
}

func clear(p *playback) { *p = playback{Name: p.Name, Mode: p.Mode} }

const airEndGrace = 3 * time.Second

func (w *worker) clearPlayback() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cancelEndLocked()
	w.dacHeld = false
	w.dacReleaseAt = time.Time{}
	clear(&w.current)
	w.saveLocked()
}

func (w *worker) cancelEndLocked() {
	if w.endTimer != nil {
		w.endTimer.Stop()
		w.endTimer = nil
	}
}

func (w *worker) markPlaybackStarting() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cancelEndLocked()
	w.current.Active = true
	w.current.Buffering = true
	w.current.Paused = false
	w.current.BitrateBps, w.current.BitrateAt = 0, 0
	w.saveLocked()
}

// A player ending can be followed by a new stream on the same AirPlay session.
func (w *worker) markPlayerEnded(grace time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.current.Active {
		return
	}
	w.cancelEndLocked()
	w.current.Buffering = true
	w.current.Paused = false
	w.current.BitrateBps, w.current.BitrateAt = 0, 0
	var timer *time.Timer
	timer = time.AfterFunc(grace, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.endTimer != timer {
			return
		}
		w.endTimer = nil
		clear(&w.current)
		w.saveLocked()
	})
	w.endTimer = timer
	w.saveLocked()
}

func (w *worker) markAudioReady(output string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.current.Active || w.endTimer != nil {
		return
	}
	if output == "" && !w.current.Buffering && !w.current.Paused {
		return
	}
	w.current.Buffering, w.current.Paused = false, false
	if output != "" {
		w.current.Output = output
	}
	w.saveLocked()
}

func (w *worker) stop(force bool) error {
	w.mu.Lock()
	proc, done := w.child, w.done
	dropFn := w.gracefulDrop
	if !force && !w.current.Active && !w.dacHeld && !time.Now().Before(w.dacReleaseAt) {
		proc = nil
	}
	w.mu.Unlock()
	if proc == nil {
		return nil
	}
	pid := proc.Process.Pid
	if !force && dropFn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
		err := dropFn(ctx, pid)
		cancel()
		if err == nil {
			log.Print("AirPlay dropped session gracefully without restart")
			return nil
		}
		log.Print("AirPlay graceful drop unavailable, restarting worker: ", err)
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(700 * time.Millisecond):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			return errors.New("AirPlay output did not close")
		}
	}
	return nil
}

func dbusCall(ctx context.Context, args ...string) error {
	if strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS")) == "" {
		return errors.New("session D-Bus address not set")
	}
	cmdArgs := append([]string{
		"--session",
		"--dest=org.gnome.ShairportSync",
		"--print-reply",
		"/org/gnome/ShairportSync",
	}, args...)
	cmd := exec.CommandContext(ctx, "dbus-send", cmdArgs...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%w (%s)", err, msg)
		}
		return err
	}
	return nil
}

func alsaPlaybackDevicePath() string {
	card := strings.TrimSpace(os.Getenv("ALSA_CARD"))
	if card == "" {
		card = "0"
	}
	dev := strings.TrimSpace(os.Getenv("ALSA_PCM_DEVICE"))
	if dev == "" {
		dev = "0"
	}
	return fmt.Sprintf("/dev/snd/pcmC%sD%sp", card, dev)
}

func procHoldsPath(pid int, targetPath string) (bool, error) {
	if pid <= 0 {
		return false, errors.New("invalid pid")
	}
	fdDir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		link, err := os.Readlink(filepath.Join(fdDir, entry.Name()))
		if err != nil {
			continue
		}
		if link == targetPath || strings.HasPrefix(link, targetPath+" ") {
			return true, nil
		}
	}
	return false, nil
}

func gracefulDropSession(ctx context.Context, pid int) error {
	if strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS")) == "" {
		return errors.New("session D-Bus unavailable")
	}
	// Disable standby keepalive first so shairport-sync closes ALSA immediately on DropSession
	// instead of waiting for active_state_timeout (3s).
	setOffCtx, cancelOff := context.WithTimeout(ctx, 350*time.Millisecond)
	err := dbusCall(setOffCtx,
		"org.freedesktop.DBus.Properties.Set",
		"string:org.gnome.ShairportSync",
		"string:DisableStandbyMode",
		"variant:string:Off",
	)
	cancelOff()
	if err != nil {
		return fmt.Errorf("disable standby off: %w", err)
	}
	restoreAuto := func() {
		restoreCtx, cancelRestore := context.WithTimeout(context.Background(), 350*time.Millisecond)
		_ = dbusCall(restoreCtx,
			"org.freedesktop.DBus.Properties.Set",
			"string:org.gnome.ShairportSync",
			"string:DisableStandbyMode",
			"variant:string:Auto",
		)
		cancelRestore()
	}

	dropCtx, cancelDrop := context.WithTimeout(ctx, 450*time.Millisecond)
	dropErr := dbusCall(dropCtx, "org.gnome.ShairportSync.DropSession")
	cancelDrop()
	if dropErr != nil {
		restoreAuto()
		return fmt.Errorf("drop session: %w", dropErr)
	}

	pcmPath := alsaPlaybackDevicePath()
	deadline := time.Now().Add(450 * time.Millisecond)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	for {
		held, checkErr := procHoldsPath(pid, pcmPath)
		if checkErr != nil {
			restoreAuto()
			return fmt.Errorf("inspect worker fds: %w", checkErr)
		}
		if !held {
			restoreAuto()
			return nil
		}
		if !time.Now().Before(deadline) {
			restoreAuto()
			return errors.New("ALSA device did not close after DropSession")
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func isVirtualInterface(name string) bool {
	for _, prefix := range []string{"lo", "docker", "br-", "veth", "virbr", "cni", "flannel", "kube", "tailscale", "wg", "tun", "tap", "ovs-system"} {
		if name == prefix || strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func parseDefaultInterface(r io.Reader) string {
	scanner := bufio.NewScanner(r)
	bestName := ""
	bestMetric := int(^uint(0) >> 1)
	first := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if first {
			first = false
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		iface, dest, flagsHex, metricStr := fields[0], fields[1], fields[3], fields[6]
		if dest != "00000000" || isVirtualInterface(iface) {
			continue
		}
		flags, err := strconv.ParseUint(flagsHex, 16, 32)
		if err != nil || flags&0x1 == 0 {
			continue
		}
		metric, err := strconv.Atoi(metricStr)
		if err != nil {
			metric = 0
		}
		if bestName == "" || metric < bestMetric {
			bestName = iface
			bestMetric = metric
		}
	}
	return bestName
}

func detectAirPlayInterface() string {
	if explicit := strings.TrimSpace(os.Getenv("AIRPLAY_INTERFACE")); explicit != "" {
		switch strings.ToLower(explicit) {
		case "none", "all":
			return ""
		case "auto":
		default:
			return explicit
		}
	}
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return ""
	}
	defer f.Close()
	iface := parseDefaultInterface(f)
	if iface == "" {
		return ""
	}
	if nic, err := net.InterfaceByName(iface); err != nil || nic.Flags&net.FlagUp == 0 || nic.Flags&net.FlagLoopback != 0 {
		return ""
	}
	return iface
}

func releaseOther(ctx context.Context) error {
	c := http.Client{Timeout: 1400 * time.Millisecond}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:18492/api/status", nil)
	r, err := c.Do(req)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return nil
		}
		return err
	}
	var s struct {
		ActiveSource string `json:"active_source"`
	}
	err = json.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&s)
	r.Body.Close()
	if err != nil {
		return err
	}
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("bridge status: %d", r.StatusCode)
	}
	if s.ActiveSource == "idle" {
		return nil
	}
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:18492/api/control", strings.NewReader(`{"action":"stop_all"}`))
	req.Header.Set("Content-Type", "application/json")
	r, err = c.Do(req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("bridge stop: %d", r.StatusCode)
	}
	return nil
}

func (w *worker) startSession(r *http.Request) error {
	unlock, err := dualcast.TryLock(w.dir)
	if err != nil {
		return err
	}
	defer unlock()
	w.mu.Lock()
	alreadyOwnsOutput := w.current.Active
	w.mu.Unlock()
	if !alreadyOwnsOutput {
		ctx, cancel := context.WithTimeout(r.Context(), 2100*time.Millisecond)
		defer cancel()
		if err := releaseOther(ctx); err != nil {
			return err
		}
	}
	w.markPlaybackStarting()
	if !alreadyOwnsOutput {
		log.Print("AirPlay took the sound card")
	}
	return nil
}

func (w *worker) handle(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var err error
	switch r.URL.Path {
	case "/start":
		err = w.startSession(r)
	case "/end":
		w.markPlayerEnded(airEndGrace)
	case "/interrupt":
		err = w.stop(false)
		if err == nil {
			w.clearPlayback()
		}
	case "/cancel":
		go w.stop(true)
	default:
		rw.WriteHeader(http.StatusNotFound)
		return
	}
	if err != nil {
		log.Print("AirPlay handoff: ", err)
		rw.WriteHeader(http.StatusConflict)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

type item struct {
	Type string `xml:"type"`
	Code string `xml:"code"`
	Data string `xml:"data"`
}

func fourcc(s string) string {
	data, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(data) != 4 {
		return ""
	}
	return string(data)
}

func (w *worker) readMetadata(path string) {
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		log.Print("open AirPlay metadata: ", err)
		return
	}
	defer f.Close()
	w.readMetadataStream(f)
}

const maxMetadataBuffer = 8 * 1024 * 1024

var (
	itemOpenTag  = []byte("<item>")
	itemCloseTag = []byte("</item>")
)

// readMetadataStream extracts complete <item>...</item> records one by one so a
// truncated frame left behind when shairport-sync is interrupted never kills
// the metadata reader goroutine.
func (w *worker) readMetadataStream(r io.Reader) {
	reader := bufio.NewReaderSize(r, 64*1024)
	buf := make([]byte, 0, 64*1024)
	chunk := make([]byte, 32*1024)
	for {
		n, err := reader.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			buf = w.drainMetadataItems(buf)
			if len(buf) > maxMetadataBuffer {
				if start := bytes.LastIndex(buf, itemOpenTag); start >= 0 {
					buf = append(buf[:0], buf[start:]...)
				} else {
					buf = buf[:0]
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Print("read AirPlay metadata: ", err)
			}
			return
		}
	}
}

func (w *worker) drainMetadataItems(buf []byte) []byte {
	for {
		end := bytes.Index(buf, itemCloseTag)
		if end < 0 {
			return buf
		}
		fragment := buf[:end+len(itemCloseTag)]
		// Use the last <item> before </item> to skip any truncated fragment
		// left in the FIFO when a previous shairport-sync process was killed.
		if start := bytes.LastIndex(fragment[:end], itemOpenTag); start >= 0 {
			var entry item
			if err := xml.Unmarshal(fragment[start:], &entry); err != nil {
				log.Print("decode AirPlay metadata item skipped: ", err)
			} else {
				w.handleMetadataItem(entry)
			}
		}
		remaining := len(buf) - (end + len(itemCloseTag))
		copy(buf, buf[end+len(itemCloseTag):])
		buf = buf[:remaining]
	}
}

func (w *worker) handleMetadataItem(entry item) {
	code, kind := fourcc(entry.Code), fourcc(entry.Type)
	if len(entry.Data) > 7*1024*1024 {
		return
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Data))
	if err != nil {
		return
	}
	if kind == "ssnc" && code == "PICT" {
		if len(b) < 8 || !(bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}) || bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n"))) {
			return
		}
		if dualcast.Write(w.dir, "air-cover", b) == nil {
			w.update(func(p *playback) { p.Cover = strconv.FormatInt(time.Now().UnixNano(), 10) })
		}
		return
	}
	if len(b) > 512 {
		return
	}
	s := strings.TrimSpace(string(b))
	switch kind + "/" + code {
	case "core/minm":
		w.update(func(p *playback) {
			if p.Title != "" && p.Title != s {
				p.Cover = ""
			}
			p.Title = s
		})
	case "core/asar":
		w.update(func(p *playback) { p.Artist = s })
	case "core/asal":
		w.update(func(p *playback) { p.Album = s })
	case "ssnc/snam":
		w.update(func(p *playback) { p.Sender = s })
	case "ssnc/clip":
		w.update(func(p *playback) { p.IP = s })
	case "ssnc/styp":
		w.update(func(p *playback) { p.Stream = s })
	case "ssnc/sdsc":
		w.update(func(p *playback) { p.Codec = s })
	case "ssnc/odsc":
		w.markAudioReady(s)
	case "ssnc/prsm", "ssnc/phb0", "ssnc/phbt":
		w.markAudioReady("")
	case "ssnc/abeg", "ssnc/aend":
		w.mu.Lock()
		wasHeld := w.dacHeld
		w.dacHeld = code == "abeg"
		if !w.dacHeld && wasHeld {
			// The ALSA monitor closes on its next tick after aend.
			w.dacReleaseAt = time.Now().Add(150 * time.Millisecond)
		}
		w.mu.Unlock()
	case "ssnc/pfls":
		w.update(func(p *playback) {
			if p.Active && !p.Paused {
				p.Buffering = true
				p.BitrateBps, p.BitrateAt = 0, 0
			}
		})
	case "ssnc/paus":
		w.update(func(p *playback) {
			if p.Active {
				p.Paused = true
				p.Buffering = false
				p.BitrateBps, p.BitrateAt = 0, 0
			}
		})
	case "ssnc/pres":
		w.update(func(p *playback) {
			if p.Active && p.Paused {
				p.Paused = false
				p.Buffering = true
			}
		})
	case "ssnc/abtr":
		rate, err := strconv.ParseUint(s, 10, 64)
		if err == nil && rate > 0 && rate <= 100_000_000 {
			w.mu.Lock()
			if w.current.Active && !w.current.Paused && w.endTimer == nil {
				w.current.BitrateBps = rate
				w.current.BitrateAt = time.Now().UnixMilli()
				w.saveLocked()
			}
			w.mu.Unlock()
		}
	}
}

func (w *worker) supervise(ctx context.Context, settings dualcast.Settings, cfg string) {
	for ctx.Err() == nil {
		args := []string{"-c", cfg, "--service-type=" + settings.AirMode, "-p", "7000", "-a", settings.Name, "--",
			"-d", "hw:" + os.Getenv("ALSA_CARD") + "," + os.Getenv("ALSA_PCM_DEVICE")}
		if mixer := os.Getenv("ALSA_MIXER"); mixer != "" && mixer != "software" {
			args = append(args, "-m", "hw:"+os.Getenv("ALSA_CARD"), "-c", mixer)
		}
		cmd := exec.Command("/run.sh", args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		w.mu.Lock()
		err := cmd.Start()
		if err == nil {
			w.child, w.done = cmd, make(chan struct{})
		}
		w.mu.Unlock()
		if err == nil {
			err = cmd.Wait()
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			w.mu.Lock()
			w.child = nil
			close(w.done)
			w.mu.Unlock()
			w.clearPlayback()
		}
		if ctx.Err() == nil {
			log.Print("AirPlay worker exited, restarting: ", err)
			select {
			case <-ctx.Done():
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
}

func server(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	settings := dualcast.ReadSettings(dir)
	w := worker{
		dir:          dir,
		current:      playback{Name: settings.Name, Mode: settings.AirMode},
		gracefulDrop: gracefulDropSession,
	}
	w.update(func(*playback) {})
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cfg := filepath.Join(os.TempDir(), "dualcast-air.conf")
	fifo := filepath.Join(os.TempDir(), "dualcast-metadata")
	_ = os.Remove(fifo)
	if err := syscall.Mkfifo(fifo, 0666); err != nil {
		return err
	}
	if err := os.Chmod(fifo, 0666); err != nil {
		return err
	}
	remote := ""
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" {
		remote = `dbus_service_bus = "session"; mpris_service_bus = "session";`
	}
	ifaceOpt := ""
	if iface := detectAirPlayInterface(); iface != "" {
		ifaceOpt = fmt.Sprintf(`interface = %q; `, iface)
		log.Printf("AirPlay mDNS interface: %s", iface)
	}
	data := fmt.Sprintf(`general = { output_backend = "alsa"; %saudio_backend_buffer_desired_length_in_seconds = 0.12; audio_backend_buffer_interpolation_threshold_in_seconds = 0.04; drift_tolerance_in_seconds = 0.004; volume_control_profile = "dasl_tapered"; volume_control_combined_hardware_priority = "yes"; %s };
metadata = { enabled = "yes"; include_cover_art = "yes"; progress_interval = 0.25; bitrate_stats_interval = 1.0; pipe_name = %q; };
alsa = { use_precision_timing = "auto"; disable_standby_mode = "auto"; disable_standby_mode_silence_threshold = 0.02; disable_standby_mode_silence_scan_interval = 0.01; };
sessioncontrol = {
  run_this_before_play_begins = %q;
  run_this_after_play_ends = %q;
  wait_for_completion = "yes";
  allow_session_interruption = "yes";
  active_state_timeout = 3.0;
};
`, ifaceOpt, remote, fifo, self+" start", self+" end")
	if err := os.WriteFile(cfg, []byte(data), 0644); err != nil {
		return err
	}
	go w.readMetadata(fifo)
	socket := filepath.Join(dir, "air.sock")
	_ = os.Remove(socket)
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer l.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	s := http.Server{Handler: http.HandlerFunc(w.handle), ReadHeaderTimeout: 2 * time.Second}
	go func() { <-ctx.Done(); _ = w.stop(true); _ = s.Close() }()
	go w.supervise(ctx, settings, cfg)
	err = s.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: dualcast-air serve|start|end|name")
	}
	dir := os.Getenv("DUALCAST_STATE")
	if dir == "" {
		dir = "/state"
	}
	cmd := os.Args[1]
	switch cmd {
	case "name":
		fmt.Print(dualcast.ReadSettings(dir).Name)
	case "serve":
		if err := server(dir); err != nil {
			log.Fatal(err)
		}
	case "start", "end":
		if err := dualcast.CallAir(context.Background(), dir, "/"+cmd, false); err != nil {
			if cmd == "start" {
				_ = dualcast.CallAir(context.Background(), dir, "/cancel", true)
			}
			log.Fatal(err)
		}
	default:
		log.Fatal("unknown command")
	}
}
