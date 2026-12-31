package media

import (
	"bytes"
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDecodeOggOpus(t *testing.T) {
	data, err := os.ReadFile("testdata/tone.ogg") // 2 s of a 440 Hz tone
	if err != nil {
		t.Fatal(err)
	}
	pcm, err := DecodeOggOpus(data, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(pcm); n < 2*SpeechRate || n > 2*SpeechRate+SpeechRate/10 {
		t.Fatalf("%d samples, want about %d", n, 2*SpeechRate)
	}
	// Count the upward zero crossings of the middle second: 440 of them.
	crossings := 0
	for i := SpeechRate / 2; i < SpeechRate*3/2; i++ {
		if pcm[i] < 0 && pcm[i+1] >= 0 {
			crossings++
		}
	}
	if crossings < 435 || crossings > 445 {
		t.Errorf("%d Hz, want 440", crossings)
	}
}

func TestDecodeOggOpusRefusals(t *testing.T) {
	data, err := os.ReadFile("testdata/tone.ogg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeOggOpus(data, time.Second); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Errorf("too long: %v", err)
	}
	if _, err := DecodeOggOpus([]byte("ID3 an mp3 file"), time.Minute); err == nil {
		t.Error("an mp3 was accepted")
	}
	// Damaged files must fail or decode, never panic.
	for i := 0; i < len(data); i += 7 {
		_, _ = DecodeOggOpus(data[:i], time.Minute)
		bad := bytes.Clone(data)
		bad[i] ^= 0xff
		_, _ = DecodeOggOpus(bad, time.Minute)
	}
}

func TestEncodeWAV(t *testing.T) {
	w := EncodeWAV([]int16{1, -2, 3})
	if len(w) != 50 || string(w[:4]) != "RIFF" || string(w[8:16]) != "WAVEfmt " || binary.LittleEndian.Uint32(w[4:]) != 42 ||
		binary.LittleEndian.Uint32(w[24:]) != SpeechRate || binary.LittleEndian.Uint32(w[40:]) != 6 || int16(binary.LittleEndian.Uint16(w[46:])) != -2 {
		t.Errorf("bad WAV: %x", w)
	}
}
