package transcribe

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"askmywa/internal/media"
)

// voice returns loud audio with silences of 0.4 s centred on these seconds.
func voice(seconds float64, silences ...float64) []int16 {
	pcm := make([]int16, int(seconds*media.SpeechRate))
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(float64(i)/7))
		for _, s := range silences {
			if math.Abs(float64(i)/media.SpeechRate-s) < 0.2 {
				pcm[i] = 0
			}
		}
	}
	return pcm
}

func TestBlocks(t *testing.T) {
	for name, tc := range map[string]struct {
		pcm  []int16
		want string
	}{
		"empty":             {nil, "0.0 0.0"},
		"short":             {voice(7.4, 3.5), "0.0 7.4"},
		"cut in silences":   {voice(16, 4.5, 8, 13), "0.0 4.4 7.9 12.9 16.0"},
		"never under 3 s":   {voice(8, 1, 5), "0.0 4.9 8.0"},
		"speech never ends": {voice(20), ""},
	} {
		limits := blocks(tc.pcm)
		var got []string
		for i, l := range limits {
			got = append(got, fmt.Sprintf("%.1f", float64(l)/media.SpeechRate))
			if n := l - limits[max(i-1, 0)]; i > 0 && (n > blockMax+blockMin || n < 0) {
				t.Errorf("%s: a block of %d samples", name, n)
			}
		}
		if s := strings.Join(got, " "); tc.want != "" && s != tc.want {
			t.Errorf("%s: %s, want %s", name, s, tc.want)
		}
		if limits[len(limits)-1] != len(tc.pcm) {
			t.Errorf("%s: the end is lost: %v", name, limits)
		}
	}
}

func TestSpans(t *testing.T) {
	const s = media.SpeechRate
	languages := []string{"fr", "ar", "en"}
	fr, ar := heard{4 * s, []float64{0.95, 0.01, 0.02}}, heard{4 * s, []float64{0.01, 0.9, 0.02}}
	silence := heard{}
	for name, tc := range map[string]struct {
		said []heard
		want string
	}{
		"nobody speaks":           {[]heard{silence, silence}, ""},
		"one language":            {[]heard{fr, fr, silence, fr}, "0-4 fr"},
		"two languages":           {[]heard{fr, fr, ar, ar}, "0-2 fr, 2-4 ar"},
		"a passage in the middle": {[]heard{ar, ar, fr, ar, ar}, "0-2 ar, 2-3 fr, 3-5 ar"},
		"a doubtful block":        {[]heard{fr, {4 * s, []float64{0.3, 0.1, 0.5}}, fr}, "0-3 fr"},
		// Most of the probability can go to languages nobody chose.
		"a block like no language":  {[]heard{fr, ar, {3 * s, []float64{0.001, 0.08, 0.001}}}, "0-1 fr, 1-3 ar"},
		"a sure but tiny block":     {[]heard{fr, {s / 4, []float64{0.01, 0.98, 0.01}}, fr}, "0-3 fr"},
		"a tiny note is still read": {[]heard{{s / 4, []float64{0.2, 0.6, 0.2}}}, "0-1 ar"},
	} {
		limits := []int{0}
		for i := range tc.said {
			limits = append(limits, i+1)
		}
		var got []string
		for _, sp := range spans(limits, tc.said, languages) {
			got = append(got, fmt.Sprintf("%d-%d %s", sp.from, sp.to, sp.lang))
		}
		if g := strings.Join(got, ", "); g != tc.want {
			t.Errorf("%s: %q, want %q", name, g, tc.want)
		}
	}
}

func TestChoose(t *testing.T) {
	dir := t.TempDir()
	installed := []Pack{{Name: "fr-de"}, {Name: "ar"}, {Name: "ku"}}
	check := func(want string) {
		t.Helper()
		if got := strings.Join(chosen(dir, installed), " "); got != want {
			t.Errorf("languages: %q, want %q", got, want)
		}
	}
	check("fr de ar ku-Kurmanji ku-Sorani")
	if err := Choose(dir, []string{" AR", "fr", "fr", "en"}); err != nil {
		t.Fatal(err)
	}
	check("ar fr") // no pack reads English
	if err := Choose(dir, []string{"ku", "fr-de"}); err != nil {
		t.Fatal(err)
	}
	check("ku-Kurmanji ku-Sorani fr de")
	if err := Choose(dir, []string{"tlh"}); err == nil {
		t.Error("an unknown language was accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, languagesFile), []byte("../x\nes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("fr de ar ku-Kurmanji ku-Sorani")
}
