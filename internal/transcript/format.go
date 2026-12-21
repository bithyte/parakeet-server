package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// Options selects and tunes the output of Render.
type Options struct {
	Format   string  // json, text, verbose_json, srt or vtt
	Language string  // echoed in verbose_json; "unknown" when empty
	Words    bool    // add the words array to verbose_json
	Duration float64 // audio length in seconds, for verbose_json
}

// ValidFormat reports whether f is a supported response format.
func ValidFormat(f string) bool {
	switch f {
	case "json", "text", "verbose_json", "srt", "vtt":
		return true
	}
	return false
}

// Render formats the chunks as o.Format and returns the body and its
// Content-Type.
func Render(chunks []Chunk, o Options) (body []byte, contentType string, err error) {
	switch o.Format {
	case "json":
		body, err = encodeJSON(struct {
			Text string `json:"text"`
		}{Text(chunks)})
		return body, "application/json; charset=utf-8", err
	case "text":
		return []byte(Text(chunks) + "\n"), "text/plain; charset=utf-8", nil
	case "verbose_json":
		body, err = verboseJSON(chunks, o)
		return body, "application/json; charset=utf-8", err
	case "srt":
		return cues(Segments(chunks), true), "text/plain; charset=utf-8", nil
	case "vtt":
		return append([]byte("WEBVTT\n\n"), cues(Segments(chunks), false)...), "text/vtt; charset=utf-8", nil
	}
	return nil, "", fmt.Errorf("unsupported response format %q", o.Format)
}

// encodeJSON marshals v without HTML escaping and without the encoder's
// trailing newline.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

type verboseSegment struct {
	ID               int     `json:"id"`
	Seek             int     `json:"seek"`
	Start            float64 `json:"start"`
	End              float64 `json:"end"`
	Text             string  `json:"text"`
	Tokens           []int   `json:"tokens"`
	Temperature      float64 `json:"temperature"`
	AvgLogProb       float64 `json:"avg_logprob"`
	CompressionRatio float64 `json:"compression_ratio"`
	NoSpeechProb     float64 `json:"no_speech_prob"`
}

type verboseWord struct {
	Word  string  `json:"word"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// verboseResponse fixes the key order. Words is a pointer so that nil omits
// the key while a pointer to an empty slice still renders "words":[].
type verboseResponse struct {
	Task     string           `json:"task"`
	Language string           `json:"language"`
	Duration float64          `json:"duration"`
	Text     string           `json:"text"`
	Segments []verboseSegment `json:"segments"`
	Words    *[]verboseWord   `json:"words,omitempty"`
}

func verboseJSON(chunks []Chunk, o Options) ([]byte, error) {
	lang := o.Language
	if lang == "" {
		lang = "unknown"
	}
	segs := Segments(chunks)
	resp := verboseResponse{
		Task:     "transcribe",
		Language: lang,
		Duration: roundMS(o.Duration),
		Text:     Text(chunks),
		Segments: make([]verboseSegment, 0, len(segs)),
	}
	words := []verboseWord{}
	for _, s := range segs {
		resp.Segments = append(resp.Segments, verboseSegment{
			ID:         s.ID,
			Start:      roundMS(s.Start),
			End:        roundMS(s.End),
			Text:       s.Text,
			Tokens:     []int{},
			AvgLogProb: s.AvgLogProb,
		})
		if o.Words {
			for _, w := range s.Words {
				words = append(words, verboseWord{w.Text, roundMS(w.Start), roundMS(w.End)})
			}
		}
	}
	if o.Words {
		resp.Words = &words
	}
	return encodeJSON(resp)
}

func roundMS(x float64) float64 { return math.Round(x*1000) / 1000 }

// cues renders one cue per segment. SRT cues are numbered from 1 and use a
// comma before the milliseconds; VTT cues have no number and use a dot.
func cues(segs []Segment, srt bool) []byte {
	var sb strings.Builder
	for i, s := range segs {
		if srt {
			fmt.Fprintf(&sb, "%d\n", i+1)
		}
		fmt.Fprintf(&sb, "%s --> %s\n%s\n\n",
			timestamp(s.Start, srt), timestamp(s.End, srt), strings.TrimPrefix(s.Text, " "))
	}
	return []byte(sb.String())
}

// timestamp formats seconds as HH:MM:SS,mmm (srt) or HH:MM:SS.mmm. Hours
// have at least two digits and may have more.
func timestamp(sec float64, srt bool) string {
	ms := int64(math.Round(sec * 1000))
	if ms < 0 {
		ms = 0
	}
	sep := '.'
	if srt {
		sep = ','
	}
	return fmt.Sprintf("%02d:%02d:%02d%c%03d", ms/3600000, ms/60000%60, ms/1000%60, sep, ms%1000)
}
