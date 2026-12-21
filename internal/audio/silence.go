// Package audio holds the silence detection and chunk cut rule used to split
// long recordings before transcription.
package audio

import "math"

// SampleRate is the sample rate of all audio inside the server (16 kHz mono).
const SampleRate = 16000

// Silence is a quiet interval in seconds, relative to the start of the
// buffer. Open means it runs to the end of the buffer, so its true length is
// unknown.
type Silence struct {
	Start, End float64
	Open       bool
}

// amplitudeThreshold converts a level in dBFS to a linear amplitude. A sample
// x counts as quiet when |x| <= threshold.
func amplitudeThreshold(db float64) float32 {
	return float32(math.Pow(10, db/20))
}

// DetectSilences returns the runs of samples at or below silenceDB (dBFS)
// that last at least minSeconds.
func DetectSilences(pcm []float32, silenceDB, minSeconds float64) []Silence {
	thr := amplitudeThreshold(silenceDB)
	var out []Silence
	run := -1 // index where the current quiet run began, or -1
	flush := func(end int) {
		if run >= 0 && float64(end-run)/SampleRate >= minSeconds {
			out = append(out, Silence{
				Start: float64(run) / SampleRate,
				End:   float64(end) / SampleRate,
				Open:  end == len(pcm),
			})
		}
		run = -1
	}
	for i, x := range pcm {
		if x <= thr && x >= -thr {
			if run < 0 {
				run = i
			}
		} else {
			flush(i)
		}
	}
	flush(len(pcm))
	return out
}

// NextCut returns where to end the next chunk of a buffer bufSeconds long: the
// midpoint of the last closed silence whose midpoint lies in
// (chunkMin, chunkMax], else chunkMax. Silences are relative to the buffer
// start. Callers only call it when bufSeconds > chunkMax.
func NextCut(bufSeconds float64, silences []Silence, chunkMin, chunkMax float64) float64 {
	cut := chunkMax
	best := math.Inf(-1)
	for _, s := range silences {
		if s.Open {
			continue
		}
		if m := (s.Start + s.End) / 2; m > chunkMin && m <= chunkMax && m > best {
			best, cut = m, m
		}
	}
	return cut
}
