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

// An update restarts the daemon: it must wait for work in progress.
func TestBusyWhileWorking(t *testing.T) {
	d, v := voiceDaemon(t, slog.New(slog.DiscardHandler))
	if d.busy() {
		t.Fatal("an idle daemon says it is busy")
	}
	p := putVoice(t, d, "V1", "audio")
	d.queueVoice(p)
	if !d.busy() {
		t.Error("a voice note is waiting")
	}
	<-d.voiceQueue
	busyInside := false
	d.voice = watchVoice{v, func() { busyInside = d.busy() }}
	raw := []byte(`{"message_id":"V1","chat_jid":"` + voiceChat + `"}`)
	if _, err := d.Handle(context.Background(), ipc.MethodTranscribe, raw); err != nil {
		t.Fatal(err)
	}
	if !busyInside || d.busy() {
		t.Errorf("during a request: %v, after: %v", busyInside, d.busy())
	}
	d.pair.active = true
	if !d.busy() {
		t.Error("a pairing code is waiting")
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
