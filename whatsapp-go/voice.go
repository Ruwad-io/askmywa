package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"askmywa/internal/config"
	"askmywa/internal/ipc"
	"askmywa/internal/security"
	"askmywa/internal/store"
	"askmywa/internal/textfold"
	"askmywa/internal/transcribe"
)

// runVoiceSetup downloads the speech models. The running daemon notices them
// by itself: it needs no restart.
func runVoiceSetup(args []string) error {
	fs := flag.NewFlagSet("voice-setup", flag.ExitOnError)
	dataDir, sendRoot := pathFlags(fs)
	languages := fs.String("languages", strings.Join(transcribe.DefaultLanguages, ","), "languages spoken in your voice notes, among "+strings.Join(transcribe.Languages(), " "))
	if err := fs.Parse(args); err != nil {
		return err
	}
	paths, err := resolvePaths(*dataDir, *sendRoot)
	if err != nil {
		return err
	}
	if err := handOver(paths); err != nil {
		return err
	}
	wanted := strings.Split(*languages, ",")
	missing, err := transcribe.Missing(paths.VoiceDir, wanted)
	if err != nil {
		return err
	}
	var total int64
	for _, p := range missing {
		total += p.Size
	}
	if total > 0 {
		fmt.Printf("Downloading %d MB to %s\n", (total+999_999)/1_000_000, paths.VoiceDir)
	}
	ctx, cancel := signalContext()
	defer cancel()
	if err := transcribe.Install(ctx, paths.VoiceDir, missing, func(p transcribe.Pack) { fmt.Println("  ready:", p.Name) }); err != nil {
		return err
	}
	if err := transcribe.Choose(paths.VoiceDir, wanted); err != nil {
		return err
	}
	fmt.Printf("Voice notes in %s are now turned into text on this computer as they arrive.\n", strings.Join(wanted, ", "))
	return nil
}

// runTranscribe prints what voice notes say, to try the models. It stores
// nothing: not the text, nor the audio it downloads for --chat.
func runTranscribe(args []string) error {
	fs := flag.NewFlagSet("transcribe", flag.ExitOnError)
	dataDir, sendRoot := pathFlags(fs)
	var chats []string
	fs.Func("chat", "read the last voice notes of the chat with this `name` or number, instead of files (repeatable)", func(v string) error {
		chats = append(chats, v)
		return nil
	})
	last := fs.Int("last", 3, "how many voice notes of each --chat")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (fs.NArg() == 0) == (len(chats) == 0) || *last < 1 {
		return errors.New("give voice note files or chats: askmywa transcribe FILE.ogg... or askmywa transcribe --chat NAME [--chat NAME]... [--last 3]")
	}
	paths, err := resolvePaths(*dataDir, *sendRoot)
	if err != nil {
		return err
	}
	if err := handOver(paths); err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	e := &transcribe.Engine{Dir: paths.VoiceDir}
	if !e.Installed() {
		return transcribe.ErrNotInstalled
	}
	for _, name := range fs.Args() {
		ogg, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if err := printVoice(ctx, os.Stdout, e, ogg); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if len(chats) == 0 {
		return nil
	}
	st, err := store.Open(ctx, paths.MessagesDB, true)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, name := range chats {
		chat, err := findChat(ctx, st, name)
		if err != nil {
			fmt.Println("==", err)
			continue
		}
		notes, _, err := st.ListMessages(ctx, store.MessageQuery{ChatJID: chat.JID, MediaType: "audio", Limit: *last})
		if err != nil {
			return err
		}
		fmt.Printf("== %s: %d voice notes\n", chat.Name, len(notes))
		for _, n := range slices.Backward(notes) {
			fmt.Printf("%s, %s: ", n.Timestamp.Local().Format("2006-01-02 15:04"), n.SenderName)
			ogg, err := voiceAudio(ctx, paths, n.Message)
			if err == nil {
				err = printVoice(ctx, os.Stdout, e, ogg)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				fmt.Println("not read:", err)
			}
		}
	}
	return nil
}

func printVoice(ctx context.Context, w io.Writer, e *transcribe.Engine, ogg []byte) error {
	started := time.Now()
	res, err := e.Transcribe(ctx, ogg)
	if err != nil {
		return err
	}
	if res.Text == "" {
		_, err = fmt.Fprintln(w, "no speech recognised")
		return err
	}
	_, err = fmt.Fprintf(w, "[%s, read in %.0f s] %s\n", strings.Join(res.Languages, "+"), time.Since(started).Seconds(), res.Text)
	return err
}

// findChat returns the only chat that name designates: the one called
// exactly that, or the only one whose name contains it.
func findChat(ctx context.Context, st *store.Store, name string) (store.Chat, error) {
	found, _, err := st.ListChats(ctx, store.ChatQuery{Query: name, Limit: 20})
	if err != nil {
		return store.Chat{}, err
	}
	same := slices.DeleteFunc(slices.Clone(found), func(c store.Chat) bool { return textfold.Fold(c.Name) != textfold.Fold(name) })
	if len(same) == 1 {
		return same[0], nil
	}
	switch len(found) {
	case 0:
		return store.Chat{}, fmt.Errorf("no chat matches %q", name)
	case 1:
		return found[0], nil
	}
	var names []string
	for _, c := range found {
		names = append(names, fmt.Sprintf("%q (%s)", c.Name, c.JID))
	}
	return store.Chat{}, fmt.Errorf("several chats match %q, give one of these names or numbers: %s", name, strings.Join(names, ", "))
}

// voiceAudio returns the audio of a voice note. The running daemon downloads
// it, whatever its version; the file it writes is removed, unless it was
// there before.
func voiceAudio(ctx context.Context, paths config.Paths, m store.Message) ([]byte, error) {
	saved := filepath.Join(paths.MediaDir, security.SafeDirName(m.ChatJID), security.SafeFilename(m.Filename))
	if ogg, err := os.ReadFile(saved); err == nil && len(ogg) > 0 {
		return ogg, nil
	}
	res, err := ipc.NewClient(paths.Socket).DownloadMedia(ctx, ipc.DownloadParams{MessageID: m.ID, ChatJID: m.ChatJID})
	if err != nil {
		return nil, err
	}
	ogg, err := os.ReadFile(res.Path)
	if !res.Cached && res.Path == saved {
		_ = os.Remove(saved)
	}
	return ogg, err
}
