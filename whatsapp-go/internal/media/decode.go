package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/pion/opus"
	"github.com/pion/opus/pkg/oggreader"
)

// SpeechRate is the sample rate speech recognition models expect.
const SpeechRate = 16000

// maxOpusPacket is the longest audio one Opus packet can carry (RFC 6716, 3.2.5).
const maxOpusPacket = 120 * time.Millisecond

// DecodeOggOpus decodes a voice note to 16 kHz mono samples, in Go, so that
// reading a voice note needs no ffmpeg. Audio past maxLength is refused.
func DecodeOggOpus(data []byte, maxLength time.Duration) ([]int16, error) {
	if !IsOggOpus(data) {
		return nil, ErrNotOgg
	}
	r, head, err := oggreader.NewWith(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("read the Ogg header: %w", err)
	}
	dec, err := opus.NewDecoderWithOutput(SpeechRate, 1)
	if err != nil {
		return nil, err
	}
	limit := samplesIn(maxLength)
	frame := make([]int16, samplesIn(maxOpusPacket))
	var pcm []int16
	for {
		packet, _, err := r.ParseNextPacket()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read the Ogg stream: %w", err)
		}
		if len(packet) == 0 || bytes.HasPrefix(packet, []byte("OpusTags")) {
			continue
		}
		n, err := dec.DecodeToInt16(packet, frame)
		if err != nil {
			return nil, fmt.Errorf("decode the Opus audio: %w", err)
		}
		pcm = append(pcm, frame[:n]...)
		if len(pcm) > limit {
			return nil, fmt.Errorf("the voice note is longer than %s", maxLength)
		}
	}
	// The first PreSkip samples (counted at 48 kHz) only prime the decoder.
	skip := int(head.PreSkip) * SpeechRate / 48000
	if len(pcm) <= skip {
		return nil, errors.New("the voice note holds no audio")
	}
	return pcm[skip:], nil
}

// EncodeWAV writes 16 kHz mono samples as a WAV file.
func EncodeWAV(pcm []int16) []byte {
	size := uint32(len(pcm) * 2)
	var b bytes.Buffer
	b.Grow(44 + int(size))
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, 36+size)
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, struct {
		Size             uint32
		Format, Channels uint16
		Rate, ByteRate   uint32
		Align, Bits      uint16
	}{16, 1, 1, SpeechRate, SpeechRate * 2, 2, 16})
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, size)
	_ = binary.Write(&b, binary.LittleEndian, pcm)
	return b.Bytes()
}

func samplesIn(d time.Duration) int { return int(d * SpeechRate / time.Second) }
