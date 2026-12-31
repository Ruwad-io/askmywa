package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"askmywa/internal/config"
	"askmywa/internal/ipc"
	"askmywa/internal/security"
	"askmywa/internal/store"
	"askmywa/internal/transcribe"
)

type fakeVoice struct {
	missing bool
	text    string
	err     error
	heard   []string
}

func (f *fakeVoice) Installed() bool { return !f.missing }
func (f *fakeVoice) Transcribe(_ context.Context, ogg []byte) (transcribe.Result, error) {
	f.heard = append(f.heard, string(ogg))
	return transcribe.Result{Text: f.text, Languages: []string{"fr"}}, f.err
}

const voiceChat = "33600000001@s.whatsapp.net"

func voiceDaemon(t *testing.T, log *slog.Logger) (*Daemon, *fakeVoice) {
	t.Helper()
	d, err := Prepare(context.Background(), Options{Paths: config.FromDataDir(t.TempDir()), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	v := &fakeVoice{}
	d.voice, d.voiceQueue = v, make(chan ipc.DownloadParams, 2)
	return d, v
}

// putVoice stores a voice note whose audio was already downloaded.
func putVoice(t *testing.T, d *Daemon, id, audio string) ipc.DownloadParams {
	t.Helper()
	name := id + ".ogg"
	if _, err := d.store.PutMessage(context.Background(), store.NewMessage{ID: id, ChatJID: voiceChat, SenderPhone: "33600000001", Timestamp: time.Now(),
		Media: &store.MediaInfo{MediaType: "audio", Filename: name}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(d.opts.Paths.MediaDir, security.SafeDirName(voiceChat))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(audio), 0o600); err != nil {
		t.Fatal(err)
	}
	return ipc.DownloadParams{MessageID: id, ChatJID: voiceChat}
}

func TestTranscriptIsStoredSearchableAndComputedOnce(t *testing.T) {
	var logs strings.Builder
	d, v := voiceDaemon(t, slog.New(slog.NewTextHandler(&logs, nil)))
	ctx := context.Background()
	p := putVoice(t, d, "V1", "audio-1")
	v.text = "Rendez-vous à l'école jeudi"
	for range 2 {
		res, err := d.transcribe(ctx, p)
		if err != nil || res.Text != v.text {
			t.Fatalf("transcribe: %+v, %v", res, err)
		}
	}
	if len(v.heard) != 1 || v.heard[0] != "audio-1" {
		t.Errorf("the model ran on %q, want audio-1 once", v.heard)
	}
	hits, _, err := d.store.ListMessages(ctx, store.MessageQuery{Query: "ecole jeudi"})
	if err != nil || len(hits) != 1 || hits[0].ID != "V1" || !hits[0].Transcribed {
		t.Errorf("search: %+v, %v", hits, err)
	}
	// A history sync that brings the same voice note back keeps the text.
	putVoice(t, d, "V1", "audio-1")
	if text, err := d.store.VoiceText(ctx, "V1", voiceChat); err != nil || text != v.text {
		t.Errorf("after a second write: %q, %v", text, err)
	}
	if strings.Contains(logs.String(), "jeudi") {
		t.Error("the log holds what was said")
	}
}

func TestTranscribeFailuresStoreNothing(t *testing.T) {
	d, v := voiceDaemon(t, slog.New(slog.DiscardHandler))
	ctx := context.Background()
	p := putVoice(t, d, "V1", "audio")
	v.missing = true
	if _, err := d.transcribe(ctx, p); err == nil || !strings.Contains(err.Error(), "voice-setup") {
		t.Errorf("not installed: %v", err)
	}
	v.missing, v.err = false, errors.New("boom")
	if _, err := d.transcribe(ctx, p); err == nil {
		t.Error("an engine failure was hidden")
	}
	if text, err := d.store.VoiceText(ctx, "V1", voiceChat); err != nil || text != "" {
		t.Errorf("stored %q, %v", text, err)
	}
	if _, err := d.store.PutMessage(ctx, store.NewMessage{ID: "T1", ChatJID: voiceChat, Content: "texte", Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.transcribe(ctx, ipc.DownloadParams{MessageID: "T1", ChatJID: voiceChat}); err == nil || !strings.Contains(err.Error(), "not a voice note") {
		t.Errorf("a text message: %v", err)
	}
}

func TestOnlyLiveVoiceNotesAreQueued(t *testing.T) {
	d, v := voiceDaemon(t, slog.New(slog.DiscardHandler))
	sender := types.NewJID("33600000001", types.DefaultUserServer)
	audio := func(id string, ptt bool) *events.Message {
		return &events.Message{Info: types.MessageInfo{ID: id, Timestamp: time.Now(), MessageSource: types.MessageSource{Chat: sender, Sender: sender}},
			Message: &waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(ptt), Mimetype: proto.String("audio/ogg; codecs=opus")}}}
	}
	ctx := context.Background()
	d.handleMessage(ctx, audio("SONG", false))
	once := audio("ONCE", true)
	once.IsViewOnce = true
	d.handleMessage(ctx, once)
	v.missing = true
	d.handleMessage(ctx, audio("NOMODEL", true))
	v.missing = false
	// The queue holds two: the third must be dropped, not block the events.
	for _, id := range []string{"A", "B", "C"} {
		d.handleMessage(ctx, audio(id, true))
	}
	close(d.voiceQueue)
	var got []string
	for p := range d.voiceQueue {
		got = append(got, p.MessageID)
	}
	if strings.Join(got, " ") != "A B" {
		t.Errorf("queued %q, want A B", got)
	}
}

// An update restarts the daemon: it must wait for work in progress, and
// nothing may start once it is about to restart.
func TestPauseWaitsForWork(t *testing.T) {
	d, v := voiceDaemon(t, slog.New(slog.DiscardHandler))
	canPause := func() bool {
		resume, ok := d.pause()
		if ok {
			resume()
		}
		return ok
	}
	if !canPause() {
		t.Fatal("an idle daemon cannot be paused")
	}
	p := putVoice(t, d, "V1", "audio")
	d.queueVoice(p)
	if canPause() {
		t.Error("paused with a voice note waiting")
	}
	<-d.voiceQueue
	pausedInside := true
	d.voice = watchVoice{v, func() { pausedInside = canPause() }}
	transcribe := func() error {
		_, err := d.Handle(context.Background(), ipc.MethodTranscribe, []byte(`{"message_id":"V1","chat_jid":"`+voiceChat+`"}`))
		return err
	}
	if err := transcribe(); err != nil {
		t.Fatal(err)
	}
	if pausedInside {
		t.Error("paused during a request")
	}
	resume, ok := d.pause()
	if !ok {
		t.Fatal("cannot be paused after the request")
	}
	if err := transcribe(); !errors.Is(err, errPaused) {
		t.Errorf("a request started while paused: %v", err)
	}
	if _, err := d.Handle(context.Background(), ipc.MethodStatus, nil); err != nil {
		t.Errorf("status while paused: %v", err)
	}
	done := d.work() // a history sync WhatsApp sent meanwhile
	settled := make(chan struct{})
	go func() { d.settle(context.Background()); close(settled) }()
	select {
	case <-settled:
		t.Error("restarted during a history sync")
	case <-time.After(700 * time.Millisecond):
	}
	done()
	<-settled
	resume()
	if err := transcribe(); err != nil {
		t.Errorf("after resuming: %v", err)
	}
	d.pair.active = true
	if canPause() {
		t.Error("paused with a pairing code waiting")
	}
}

type watchVoice struct {
	*fakeVoice
	watch func()
}

func (w watchVoice) Transcribe(ctx context.Context, ogg []byte) (transcribe.Result, error) {
	w.watch()
	return w.fakeVoice.Transcribe(ctx, ogg)
}
