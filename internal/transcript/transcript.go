// Package transcript turns decoded tokens into words and segments.
package transcript

import (
	"strings"
	"unicode/utf8"
)

const (
	maxSegmentSeconds = 10.0
	maxSegmentRunes   = 80
	punctuation       = `.,!?;:'"-()[]{}`
)

// Token is one decoded token. Text is rendered as the library does for a
// non-first token: a word-start token carries one leading space. Times are
// in seconds.
type Token struct {
	Text       string
	Start, End float64
	WordStart  bool
	LogProb    float64
}

// Chunk is the decoded result for one audio chunk. Token times are absolute
// (already shifted by Offset).
type Chunk struct {
	Offset, Duration float64
	Text             string
	Tokens           []Token
}

// Word is a run of tokens. Text has no leading space. End is the end of the
// last non-punctuation token. LogProbSum and NTokens cover every token.
type Word struct {
	Text       string
	Start, End float64
	LogProbSum float64
	NTokens    int
}

// Segment is a sentence-sized group of words from a single chunk. Text has
// one leading space.
type Segment struct {
	ID         int
	Start, End float64
	Text       string
	AvgLogProb float64
	Words      []Word
}

// isPunct reports whether the token text, trimmed, is a single punctuation
// rune from the library's set.
func isPunct(text string) bool {
	t := strings.TrimSpace(text)
	r, size := utf8.DecodeRuneInString(t)
	return size > 0 && size == len(t) && strings.ContainsRune(punctuation, r)
}

// Words groups tokens into words. A token starts a word when it has
// WordStart set and is not punctuation, or when it is the first token.
// Punctuation attaches to the current word without moving its End.
func Words(tokens []Token) []Word {
	var words []Word
	var sb strings.Builder
	var cur *Word
	flush := func() {
		if cur != nil {
			cur.Text = sb.String()
			words = append(words, *cur)
			cur = nil
		}
	}
	for i, tok := range tokens {
		punct := isPunct(tok.Text)
		if i == 0 || (tok.WordStart && !punct) {
			flush()
			sb.Reset()
			cur = &Word{Start: tok.Start, End: tok.End}
			sb.WriteString(strings.TrimPrefix(tok.Text, " "))
		} else if punct {
			sb.WriteString(strings.TrimSpace(tok.Text))
		} else {
			sb.WriteString(tok.Text)
		}
		if !punct {
			cur.End = tok.End
		}
		cur.LogProbSum += tok.LogProb
		cur.NTokens++
	}
	flush()
	return words
}

// Segments splits each chunk's words into segments. A segment closes after a
// word ending in '.', '?' or '!', before a word that would make it longer
// than 10 s or 80 runes, and at the end of every chunk. IDs count from 0.
func Segments(chunks []Chunk) []Segment {
	var segs []Segment
	for _, c := range chunks {
		var cur []Word
		var text string // words joined by single spaces
		closeSeg := func() {
			if len(cur) == 0 {
				return
			}
			var lp float64
			var n int
			for _, w := range cur {
				lp += w.LogProbSum
				n += w.NTokens
			}
			seg := Segment{
				ID:    len(segs),
				Start: cur[0].Start,
				End:   cur[len(cur)-1].End,
				Text:  " " + text,
				Words: cur,
			}
			if n > 0 {
				seg.AvgLogProb = lp / float64(n)
			}
			segs = append(segs, seg)
			cur, text = nil, ""
		}
		for _, w := range Words(c.Tokens) {
			if len(cur) > 0 {
				joined := text + " " + w.Text
				if w.End-cur[0].Start > maxSegmentSeconds || utf8.RuneCountInString(joined) > maxSegmentRunes {
					closeSeg()
				}
			}
			if len(cur) == 0 {
				text = w.Text
			} else {
				text += " " + w.Text
			}
			cur = append(cur, w)
			if last, _ := utf8.DecodeLastRuneInString(w.Text); last == '.' || last == '?' || last == '!' {
				closeSeg()
			}
		}
		closeSeg()
	}
	return segs
}

// Text joins the trimmed chunk texts with one space, skipping empty ones.
func Text(chunks []Chunk) string {
	var parts []string
	for _, c := range chunks {
		if t := strings.TrimSpace(c.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " ")
}
