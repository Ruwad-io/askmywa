package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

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
	missing, err := transcribe.Missing(paths.VoiceDir, strings.Split(*languages, ","))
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
	fmt.Println("Voice notes are now turned into text on this computer as they arrive.")
	return nil
}

func runTranscribe(args []string) error {
	fs := flag.NewFlagSet("transcribe", flag.ExitOnError)
	dataDir, sendRoot := pathFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("give a voice note file: askmywa transcribe [--data-dir DIR] FILE.ogg...")
	}
	paths, err := resolvePaths(*dataDir, *sendRoot)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	e := &transcribe.Engine{Dir: paths.VoiceDir}
	for _, name := range fs.Args() {
		ogg, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		res, err := e.Transcribe(ctx, ogg)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if res.Text == "" {
			fmt.Fprintln(os.Stderr, name+": no speech recognised")
			continue
		}
		fmt.Printf("[%s] %s\n", res.Language, res.Text)
	}
	return nil
}
