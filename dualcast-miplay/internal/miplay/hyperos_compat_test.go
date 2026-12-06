package miplay

import (
	"encoding/base64"
	"encoding/binary"
	"os"
	"strings"
	"testing"
)

func TestReceiverPlaybackKeyNotification(t *testing.T) {
	session, recorder := newAuthenticatedSession(t)
	session.phase = PhaseOpened
	sequence := session.notificationSeq
	if err := session.sendMediaKey("key-next", recorder.write); err != nil {
		t.Fatal(err)
	}
	frames := NewFrameDecoder()
	writes := recorder.take()
	if len(writes) != 1 {
		t.Fatalf("notification writes = %d", len(writes))
	}
	got, err := frames.Feed(writes[0])
	if err != nil || len(got) != 1 || got[0].Command != CmdNotify || got[0].Sequence != sequence ||
		string(got[0].Payload) != "\x08key-next\x00\x01" {
		t.Fatalf("playback notification = %#v, %v", got, err)
	}
}

func TestSourcePositionAndMediaStateKeepSession(t *testing.T) {
	session, recorder := newAuthenticatedSession(t)
	for _, check := range []struct{ cmd, ack Command }{
		{CmdSetPosition, CmdSetPositionAck}, {CmdSetMediaState, CmdSetMediaStateAck},
	} {
		result := stepAccepted(t, session, recorder, CommandFrame{Command: check.cmd, Sequence: 19, Payload: make([]byte, 8)})
		frames, err := NewFrameDecoder().Feed(result.Writes[0])
		if err != nil || len(frames) != 1 || frames[0].Command != check.ack || frames[0].Sequence != 19 || len(frames[0].Payload) != 0 {
			t.Fatalf("incorrect compatibility acknowledgement: %v %v", frames, err)
		}
	}
	result := stepAccepted(t, session, recorder, CommandFrame{Command: Command(0x041a)})
	if len(result.Writes) != 0 || session.Phase() != PhaseReady {
		t.Fatal("extension changed authenticated playback state")
	}
}

func TestSourcePositionDoesNotBypassAuthentication(t *testing.T) {
	session, err := NewLegacyReceiverSession([]byte(testChallenge), 0, "test", 64, testLocalHost, testLocalPort, testPeerHost, testPeerPort)
	if err != nil {
		t.Fatal(err)
	}
	result, err := session.Step(CommandFrame{Command: CmdSetPosition}, (&writeRecorder{}).write)
	if err != nil || result.Accepted || session.Authenticated() {
		t.Fatal("unauthenticated business command was accepted")
	}
}

func TestHardwareVolumeNotificationUsesMixerValue(t *testing.T) {
	session, recorder := newAuthenticatedSession(t)
	session.phase = PhaseOpened
	session.SetVolumeProvider(func() (int, bool) { return 71, true })
	if err := session.NotifyHardwareVolume(recorder.write); err != nil {
		t.Fatal(err)
	}
	writes := recorder.take()
	frames, err := NewFrameDecoder().Feed(writes[0])
	if err != nil || frames[0].Command != CmdNotify || string(frames[0].Payload) != "\x06volume\x07\x00\x00\x00\x47" {
		t.Fatalf("unexpected hardware volume notification: %v %v", frames, err)
	}
}

func TestHyperOSTrackMetadata(t *testing.T) {
	session, recorder := newAuthenticatedSession(t)
	stepAccepted(t, session, recorder, CommandFrame{Command: CmdSetMediaInfo,
		Payload: []byte(`{"mediaInfoEx":{"mTitle":"第一首","mArtist":"歌手","mCoverUrl":"https://example.com/cover.jpg"}}`)})
	info := session.MediaInfo()
	if info["title"] != "第一首" || info["artist"] != "歌手" || info["artwork"] == "" {
		t.Fatalf("unexpected JSON media info: %v", info)
	}

	nested := append([]byte("\x06mTitle\x14"), binary.BigEndian.AppendUint32(nil, uint32(len("第二首")))...)
	nested = append(nested, "第二首"...)
	payload := binary.BigEndian.AppendUint32([]byte("\x0bmediaInfoEx\x16"), uint32(len(nested)))
	payload = append(payload, nested...)
	stepAccepted(t, session, recorder, CommandFrame{Command: CmdNotify, Payload: payload})
	info = session.MediaInfo()
	if info["title"] != "第二首" || info["artwork"] != "" {
		t.Fatalf("unexpected TLV media info: %v", info)
	}
	stepAccepted(t, session, recorder, CommandFrame{Command: CmdSetMediaInfo, Payload: payload[:10]})
	if session.MediaInfo()["title"] != "第二首" {
		t.Fatal("incomplete metadata replaced the current track")
	}
}

func TestAudioPipeUsesBoundedBuffer(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	want := os.Getpagesize()
	got, err := setAudioPipeCapacity(writer, want)
	if err != nil || got != want {
		t.Fatalf("set pipe capacity = %d, %v, want %d bytes", got, err, want)
	}
}

func TestHyperOSArtworkAliasesAndImageData(t *testing.T) {
	session, recorder := newAuthenticatedSession(t)
	const png = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aEWQAAAAASUVORK5CYII="
	stepAccepted(t, session, recorder, CommandFrame{Command: CmdSetMediaInfo,
		Payload: []byte(`{"metadata":"{\"mTitle\":\"Track\",\"mArt\":\"https://example.com/album.png\"}"}`)})
	if got := session.MediaInfo()["artwork"]; got != "https://example.com/album.png" {
		t.Fatalf("missing artwork from mArt: %q", got)
	}
	stepAccepted(t, session, recorder, CommandFrame{Command: CmdNotify,
		Payload: []byte(`{"mTitle":"Next track","artworkUrl":"` + png + `"}`)})
	if got := session.MediaInfo()["artwork"]; got != png {
		t.Fatalf("missing encoded artwork: %q", got)
	}
	bare := strings.TrimPrefix(png, "data:image/png;base64,")
	stepAccepted(t, session, recorder, CommandFrame{Command: CmdSetStandaloneMediaInfo,
		Payload: []byte(`{"mTitle":"Third track","mArt":"` + bare + `"}`)})
	if got := session.MediaInfo()["artwork"]; got != png {
		t.Fatalf("missing bare encoded artwork: %q", got)
	}
	if got := validatedArtwork("data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("<svg/>"))); got != "" {
		t.Fatal("invalid image data was accepted")
	}
}

func TestTrackUpdatesFollowTheActivePhone(t *testing.T) {
	receiver := &Receiver{}
	active := &sessionRuntime{peer: "192.0.2.1"}
	receiver.noteTrack(active.peer, map[string]string{"title": "First", "artwork": "first.jpg"})
	if !receiver.beginSession(active) {
		t.Fatal("the active phone could not start")
	}
	receiver.noteTrack("192.0.2.2", map[string]string{"title": "Another phone"})
	if receiver.trackInfo["title"] != "First" {
		t.Fatal("a different phone replaced the active track")
	}
	receiver.noteTrack(active.peer, map[string]string{"title": "Second"})
	receiver.endSession(&sessionRuntime{peer: active.peer})
	if receiver.active != active || receiver.trackInfo["title"] != "Second" || receiver.trackInfo["artwork"] != "" {
		t.Fatal("companion metadata did not replace the previous track cleanly")
	}
}

func TestModernSourceRegistrationAndOpenAcknowledgements(t *testing.T) {
	session, _ := newAuthenticatedSession(t)
	// These checks exercise the business commands after Safety has decrypted them.
	session.safety = &ModernSafetyReceiver{}
	for _, check := range []struct {
		frame CommandFrame
		ack   Command
		value []byte
	}{
		{CommandFrame{Command: CmdGetMirrorMode, Sequence: 31}, CmdGetMirrorModeAck, EncodeScalar(1)},
		{CommandFrame{Command: CmdSetPlaySource, Sequence: 32}, CmdSetPlaySourceAck, nil},
		{CommandFrame{Command: CmdOpen, Sequence: 33, Payload: []byte("wfd://192.0.2.1:7236?mirrorMode=1")}, CmdOpenAck, EncodeScalar(0)},
	} {
		result, err := session.processBusiness(check.frame)
		if err != nil || !result.Accepted || len(result.Writes) == 0 {
			t.Fatalf("command %s was not accepted: %+v %v", check.frame.Command, result, err)
		}
		ack := decodeOneCommandFrame(t, result.Writes[0])
		if ack.Command != check.ack || ack.Sequence != check.frame.Sequence || string(ack.Payload) != string(check.value) {
			t.Fatalf("unexpected acknowledgement for %s: %+v", check.frame.Command, ack)
		}
	}
}

func TestLargeMetadataKeepsTrackTitle(t *testing.T) {
	session, recorder := newAuthenticatedSession(t)
	payload := []byte(`{"mTitle":"Track","mArt":"` + strings.Repeat("a", 96*1024) + `"}`)
	stepAccepted(t, session, recorder, CommandFrame{Command: CmdSetMediaInfo, Payload: payload})
	if got := session.MediaInfo(); got["title"] != "Track" || got["artwork"] != "" {
		t.Fatalf("title was lost when artwork was not usable: %v", got)
	}
}
