package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"askmywa/internal/config"
	"askmywa/internal/ipc"
	"askmywa/internal/security"
	"askmywa/internal/store"
)

func TestFindChat(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for jid, name := range map[string]string{
		"33600000001@s.whatsapp.net": "Maman",
		"33600000002@s.whatsapp.net": "Maman de Léo",
		"33600000003@s.whatsapp.net": "Élodie Martin",
		"33600000004@s.whatsapp.net": "Marc A",
		"33600000005@s.whatsapp.net": "Marc B",
	} {
		if err := st.PutChat(ctx, jid, name, false, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{"maman": "Maman", "elodie": "Élodie Martin", "léo": "Maman de Léo", "33600000005": "Marc B"} {
		if c, err := findChat(ctx, st, query); err != nil || c.Name != want {
			t.Errorf("%s: %q, %v", query, c.Name, err)
		}
	}
	for query, want := range map[string]string{"marc": `"Marc B" (33600000005@s.whatsapp.net)`, "zoé": "no chat"} {
		if _, err := findChat(ctx, st, query); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", query, err)
		}
	}
}

// mediaDaemon answers download_media as the daemon does.
type mediaDaemon struct {
	path  string
	calls int
}

func (d *mediaDaemon) Handle(_ context.Context, method string, _ json.RawMessage) (any, error) {
	d.calls++
	if method != ipc.MethodDownloadMedia {
		return nil, errors.New("unexpected " + method)
	}
	return ipc.DownloadResult{Path: d.path}, os.WriteFile(d.path, []byte("audio"), 0o600)
}

func TestVoiceAudioLeavesNoFile(t *testing.T) {
	dir, err := os.MkdirTemp("", "wa") // t.TempDir is too long for a socket on macOS
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	paths := config.FromDataDir(dir)
	m := store.Message{ID: "V1", ChatJID: "33600000001@s.whatsapp.net", Filename: "note.ogg"}
	folder := filepath.Join(paths.MediaDir, security.SafeDirName(m.ChatJID))
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	d := &mediaDaemon{path: filepath.Join(folder, m.Filename)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipc.Serve(ctx, paths.Socket, d, slog.New(slog.DiscardHandler)) }()
	defer func() { cancel(); <-done }()
	for i := 0; i < 200; i++ {
		if _, err := os.Stat(paths.Socket); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if ogg, err := voiceAudio(ctx, paths, m); err != nil || string(ogg) != "audio" {
		t.Fatalf("%q, %v", ogg, err)
	}
	if _, err := os.Stat(d.path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the downloaded audio was left: %v", err)
	}
	// A file the user downloaded before is used, and kept.
	if err := os.WriteFile(d.path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ogg, err := voiceAudio(ctx, paths, m); err != nil || string(ogg) != "mine" || d.calls != 1 {
		t.Errorf("%q, %v, %d downloads", ogg, err, d.calls)
	}
	if _, err := os.Stat(d.path); err != nil {
		t.Error("the user's file was removed")
	}
}
