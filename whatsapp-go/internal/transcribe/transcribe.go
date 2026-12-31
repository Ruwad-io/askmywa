// Package transcribe turns a voice note into text on this computer: the
// audio never leaves it, and is only ever held in memory.
//
// The recogniser is TinyASR (Telegram, Apache-2.0), a Rust library compiled
// to WebAssembly and run by wazero inside this process: askmywa stays one
// pure Go binary. The module imports nothing, so it can reach neither the
// disk nor the network, and a fault in it is an error, not a crash.
//
// The models are not bundled. Install downloads one pack per language group
// (about 30 MB each), once, and checks its SHA-256.
package transcribe

import (
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"

	"askmywa/internal/media"
)

// tinyasrWasm is built by scripts/build-tinyasr.sh.
//
//go:embed tinyasr.wasm
var tinyasrWasm []byte

// MaxLength is the longest voice note transcribed.
const MaxLength = time.Hour

// ErrNotInstalled is returned while no speech model is there.
var ErrNotInstalled = errors.New("voice note transcription is not set up on this computer: run `askmywa voice-setup` once (it downloads the speech models)")

// Result is what was heard.
type Result struct {
	// Text is empty when nobody speaks.
	Text string
	// Language is the code of the language it was read in, such as "fr".
	Language string
}

// Engine transcribes voice notes with the models Install put in Dir.
type Engine struct {
	Dir string
	// mu keeps one model in memory at a time.
	mu sync.Mutex
}

// Supported reports whether this computer can run the models: elsewhere
// wazero has no compiler and would take many times the length of the note.
func Supported() bool { return runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" }

// Installed reports whether voice notes can be transcribed.
func (e *Engine) Installed() bool {
	return e != nil && Supported() && len(installedPacks(e.Dir)) > 0
}

// Transcribe returns the words of an Ogg/Opus voice note. Calls wait for
// each other. The whole note is read in one language, the one of its first
// 30 seconds of speech: the model skips passages in another.
func (e *Engine) Transcribe(ctx context.Context, ogg []byte) (Result, error) {
	if !e.Installed() {
		return Result{}, ErrNotInstalled
	}
	pcm, err := media.DecodeOggOpus(ogg, MaxLength)
	if err != nil {
		return Result{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m, err := start(ctx, filepath.Join(e.Dir, "cache"))
	if err != nil {
		return Result{}, err
	}
	defer m.close()
	res, err := m.transcribe(e.Dir, installedPacks(e.Dir), pcm)
	if err != nil && ctx.Err() != nil {
		return Result{}, fmt.Errorf("transcription stopped: %w", ctx.Err())
	}
	return res, err
}

// machine is one running instance of the module. Its first error sticks, so
// that a sequence of calls is checked once.
type machine struct {
	ctx context.Context
	rt  wazero.Runtime
	mod api.Module
	err error
}

func start(ctx context.Context, cacheDir string) (*machine, error) {
	// Not WithCloseOnContextDone: its checks inside every loop make the models
	// 3.5 times slower. call looks at the context instead.
	cfg := wazero.NewRuntimeConfig()
	// Compiling the module takes a few seconds; the result is kept on disk.
	if cache, err := wazero.NewCompilationCacheWithDir(cacheDir); err == nil {
		cfg = cfg.WithCompilationCache(cache)
	}
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	mod, err := rt.Instantiate(ctx, tinyasrWasm)
	if err != nil {
		rt.Close(context.Background())
		return nil, fmt.Errorf("start the speech engine: %w", err)
	}
	return &machine{ctx: ctx, rt: rt, mod: mod}, nil
}

func (m *machine) close() { m.rt.Close(context.Background()) }

func (m *machine) call(name string, args ...uint64) uint32 {
	if m.err == nil {
		m.err = m.ctx.Err()
	}
	if m.err != nil {
		return 0
	}
	res, err := m.mod.ExportedFunction(name).Call(m.ctx, args...)
	if err != nil {
		m.err = fmt.Errorf("speech engine: %s: %w", name, err)
		return 0
	}
	if len(res) == 0 {
		return 0
	}
	return api.DecodeU32(res[0])
}

// buffer reserves n bytes in the module.
func (m *machine) buffer(n int) uint64 {
	p := m.call("tinylid_alloc", uint64(n))
	if p == 0 && m.err == nil {
		m.err = errors.New("speech engine: out of memory")
	}
	return uint64(p)
}

// put copies data into the module.
func (m *machine) put(data []byte) (ptr, size uint64) {
	ptr = m.buffer(len(data))
	if m.err == nil && !m.mod.Memory().Write(uint32(ptr), data) {
		m.err = errors.New("speech engine: write outside its memory")
	}
	return ptr, uint64(len(data))
}

func (m *machine) free(ptr, size uint64) { m.call("tinylid_dealloc", ptr, size) }

// text reads the NUL-terminated string at ptr.
func (m *machine) text(ptr uint32) string {
	if m.err != nil || ptr == 0 {
		return ""
	}
	mem := m.mod.Memory()
	view, ok := mem.Read(ptr, mem.Size()-ptr)
	if !ok {
		m.err = errors.New("speech engine: read outside its memory")
		return ""
	}
	for i, b := range view {
		if b == 0 {
			return string(view[:i])
		}
	}
	m.err = errors.New("speech engine: unterminated text")
	return ""
}

// errSize is the room given to the module for the reason of a failure.
const errSize = 256

func (m *machine) transcribe(dir string, installed []Pack, pcm []int16) (Result, error) {
	vad, err := readModel(dir, vadPack)
	if err != nil {
		return Result{}, err
	}
	vadPtr, vadLen := m.put(vad)
	audio, _ := m.put(floats(pcm))
	samples := uint64(len(pcm))

	lang, err := m.detect(dir, installed, vadPtr, vadLen, audio, samples)
	if err != nil || lang == "" {
		return Result{}, err
	}
	pack, ok := packFor(installed, lang)
	if !ok {
		return Result{}, fmt.Errorf("speech engine: no model for language %q", lang)
	}
	model, err := readModel(dir, pack)
	if err != nil {
		return Result{}, err
	}
	reason := m.buffer(errSize)
	modelPtr, modelLen := m.put(model)
	models := uint64(m.call("tinyasr_load", modelPtr, modelLen, vadPtr, vadLen, reason, errSize))
	m.free(modelPtr, modelLen)
	if m.err == nil && models == 0 {
		return Result{}, fmt.Errorf("load the %s model: %s", pack.Name, m.text(uint32(reason)))
	}
	code, _ := m.put(append([]byte(lang), 0))
	file := uint64(m.call("tinyasr_file_new", models, code, 0, reason, errSize))
	if m.err == nil && file == 0 {
		return Result{}, fmt.Errorf("read in %s: %s", lang, m.text(uint32(reason)))
	}
	var words []string
	const chunk = 10 * media.SpeechRate // short enough to stop soon when asked to
	for from := uint64(0); m.err == nil; {
		piece := m.call("tinyasr_file_next", file)
		if piece == 0 {
			// The module wants more audio, or has read it all.
			if from > samples {
				break
			}
			if n := min(chunk, samples-from); n > 0 {
				m.call("tinyasr_file_push", file, audio+4*from, n)
				from += n
			} else {
				m.call("tinyasr_file_finish", file)
				from = samples + 1
			}
			continue
		}
		var ws []struct {
			Text string `json:"text"`
			Join bool   `json:"join"`
		}
		if err := json.Unmarshal([]byte(m.text(piece)), &ws); err != nil && m.err == nil {
			return Result{}, fmt.Errorf("speech engine: %w", err)
		}
		for _, w := range ws {
			// Some scripts write no space between words.
			if w.Join && len(words) > 0 {
				words[len(words)-1] += w.Text
				continue
			}
			words = append(words, w.Text)
		}
	}
	if m.err != nil {
		return Result{}, m.err
	}
	return Result{Text: strings.TrimSpace(strings.Join(words, " ")), Language: lang}, nil
}

// detect returns which of the installed languages is spoken, or "" when
// there is no speech.
func (m *machine) detect(dir string, installed []Pack, vad, vadLen, audio, samples uint64) (string, error) {
	data, err := readModel(dir, lidPack)
	if err != nil {
		return "", err
	}
	ptr, size := m.put(data)
	model := uint64(m.call("tinylid_load", ptr, size))
	m.free(ptr, size)
	if m.err == nil && model == 0 {
		return "", errors.New("the language detection model is damaged: run `askmywa voice-setup` again")
	}
	if m.call("tinylid_set_vad", model, vad, vadLen) != 0 && m.err == nil {
		return "", errors.New("the voice detection model is damaged: run `askmywa voice-setup` again")
	}
	var codes []string
	for _, p := range installed {
		codes = append(codes, p.Languages()...)
	}
	list, _ := m.put(append([]byte(strings.Join(codes, ",")), 0))
	const langSize = 32
	out := m.buffer(langSize)
	// One minute is enough: the detector uses 30 s of speech.
	found := m.call("tinylid_detect", model, audio, min(samples, 60*media.SpeechRate), list, out, langSize, 0)
	m.call("tinylid_free", model)
	if m.err != nil {
		return "", m.err
	}
	if int32(found) < 0 {
		return "", errors.New("speech engine: language detection failed")
	}
	if found == 0 {
		return "", nil
	}
	return m.text(uint32(out)), m.err
}

func readModel(dir string, p Pack) ([]byte, error) {
	f, err := os.Open(filepath.Join(dir, p.file()))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("model %s: %w", p.Name, err)
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("model %s: %w", p.Name, err)
	}
	return data, nil
}

// floats converts samples to the little-endian 32-bit floats the module reads.
func floats(pcm []int16) []byte {
	out := make([]byte, 4*len(pcm))
	for i, s := range pcm {
		binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(float32(s)/32768))
	}
	return out
}
