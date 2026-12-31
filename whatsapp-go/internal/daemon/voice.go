package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"askmywa/internal/ipc"
	"askmywa/internal/security"
	"askmywa/internal/transcribe"
)

// voiceQueueSize bounds the live voice notes waiting for the model; past it
// they stay available on demand.
const voiceQueueSize = 200

// voiceEngine is the part of transcribe.Engine the daemon uses (faked in tests).
type voiceEngine interface {
	Installed() bool
	Transcribe(ctx context.Context, ogg []byte) (transcribe.Result, error)
}

// startVoice transcribes live voice notes, one at a time, in the background.
// Until `askmywa voice-setup` has run it only waits. A send-only daemon
// stores no message, so it has nothing to transcribe.
func (d *Daemon) startVoice(ctx context.Context) {
	if d.opts.SendOnly {
		return
	}
	d.voice = &transcribe.Engine{Dir: d.opts.Paths.VoiceDir}
	d.voiceQueue = make(chan ipc.DownloadParams, voiceQueueSize)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case p := <-d.voiceQueue:
				done := d.work()
				if _, err := d.transcribe(ctx, p); err != nil {
					d.log.Warn("voice note not transcribed", "id", p.MessageID, "error", err)
				}
				done()
			}
		}
	}()
}

// queueVoice never blocks: it runs on the WhatsApp event handler.
func (d *Daemon) queueVoice(p ipc.DownloadParams) {
	if d.voice == nil || !d.voice.Installed() {
		return
	}
	select {
	case d.voiceQueue <- p:
	default:
		d.log.Warn("too many voice notes waiting: this one is transcribed on demand only", "id", p.MessageID)
	}
}

// transcribe returns the text of a voice note and stores it, so that it is
// found by search and computed once.
func (d *Daemon) transcribe(ctx context.Context, p ipc.DownloadParams) (ipc.TranscribeResult, error) {
	var none ipc.TranscribeResult
	if p.MessageID == "" || p.ChatJID == "" {
		return none, errors.New("message_id and chat_jid are both required: take them from a list_messages result")
	}
	if d.voice == nil {
		return none, errors.New("a send-only server keeps no message to transcribe")
	}
	d.voiceMu.Lock()
	defer d.voiceMu.Unlock()
	// Checked under the lock: the same note may just have been transcribed.
	if text, err := d.store.VoiceText(ctx, p.MessageID, p.ChatJID); err != nil || text != "" {
		return ipc.TranscribeResult{Text: text}, err
	}
	if !d.voice.Installed() {
		return none, transcribe.ErrNotInstalled
	}
	info, err := d.store.GetMediaInfo(ctx, p.MessageID, p.ChatJID)
	if err != nil {
		return none, err
	}
	// Use the copy download_media left, if any; otherwise keep the audio in
	// memory only.
	saved := filepath.Join(d.opts.Paths.MediaDir, security.SafeDirName(p.ChatJID), security.SafeFilename(info.Filename))
	ogg, err := os.ReadFile(saved)
	if err != nil || len(ogg) == 0 {
		if ogg, err = d.fetchMedia(ctx, p.MessageID, info); err != nil {
			return none, err
		}
	}
	started := time.Now()
	res, err := d.voice.Transcribe(ctx, ogg)
	if err != nil || res.Text == "" {
		return none, err
	}
	if err := d.store.SetVoiceText(ctx, p.MessageID, p.ChatJID, res.Text); err != nil {
		return none, err
	}
	// The log never holds what was said.
	d.log.Info("voice note transcribed", "id", p.MessageID, "languages", strings.Join(res.Languages, ","), "took", time.Since(started).Round(100*time.Millisecond))
	return ipc.TranscribeResult{Text: res.Text}, nil
}
