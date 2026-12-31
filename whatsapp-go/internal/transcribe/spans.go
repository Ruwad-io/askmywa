package transcribe

import (
	"math"
	"slices"

	"askmywa/internal/media"
)

// A recogniser reads one language, so a voice note is cut into blocks at its
// quietest points, the language of each block is detected, and neighbours in
// the same language are read together. The three values below were chosen on
// notes made of French and Arabic sentences: shorter blocks are misheard,
// longer ones hide a short passage.
const (
	blockMin = 3 * media.SpeechRate
	blockMax = 6 * media.SpeechRate
	// switchCost is what the detector must gain, in log-probability, to
	// change language: one doubtful block does not.
	switchCost = 2.0
)

// littleSpeech is the speech below which a block has no say in a change of
// language.
const littleSpeech = media.SpeechRate / 2

// span is a stretch of the note, in samples, read in one language.
type span struct {
	from, to int
	lang     string
}

// heard is what the detector says of a block.
type heard struct {
	speech int       // samples
	p      []float64 // the probability of each language; nil without speech
}

// blocks returns the limits of the blocks: 0, the cuts, len(pcm).
func blocks(pcm []int16) []int {
	limits := []int{0}
	for from := 0; len(pcm)-from >= blockMax+blockMin/2; {
		from = quietest(pcm, from+blockMin, from+blockMax)
		limits = append(limits, from)
	}
	return append(limits, len(pcm))
}

// quietest returns the middle of the quietest 200 ms of pcm[from:to].
func quietest(pcm []int16, from, to int) int {
	const window, step = media.SpeechRate / 5, media.SpeechRate / 50
	best, at := int64(math.MaxInt64), (from+to)/2
	for i := from; i+window <= to; i += step {
		var energy int64
		for _, s := range pcm[i : i+window] {
			energy += int64(s) * int64(s)
		}
		if energy < best {
			best, at = energy, i+window/2
		}
	}
	return at
}

// spans gives every block one of languages, the likeliest sequence given what
// was heard in each and the cost of a change (Viterbi), and joins
// neighbours. It returns nil when nobody speaks.
func spans(limits []int, said []heard, languages []string) []span {
	if !slices.ContainsFunc(said, func(h heard) bool { return h.p != nil }) {
		return nil
	}
	score := make([]float64, len(languages))
	before := make([][]int, len(said)) // the best language of the block before
	for i, h := range said {
		next := make([]float64, len(languages))
		before[i] = make([]int, len(languages))
		for l := range languages {
			prev, best := l, score[l]
			for k := range languages {
				if s := score[k] - switchCost; s > best {
					prev, best = k, s
				}
			}
			if h.p != nil {
				gain := math.Log(max(h.p[l], 1e-3))
				if h.speech < littleSpeech {
					gain /= 10
				}
				best += gain
			}
			before[i][l], next[l] = prev, best
		}
		score = next
	}
	l := slices.Index(score, slices.Max(score))
	var out []span
	for i := len(said) - 1; i >= 0; i-- {
		if n := len(out); n > 0 && out[n-1].lang == languages[l] {
			out[n-1].from = limits[i]
		} else {
			out = append(out, span{limits[i], limits[i+1], languages[l]})
		}
		l = before[i][l]
	}
	slices.Reverse(out)
	return out
}
