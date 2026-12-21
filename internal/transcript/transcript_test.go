package transcript

import (
	"math"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWordsGroupsByWordStart(t *testing.T) {
	got := Words([]Token{
		{Text: " hel", Start: 0.0, End: 0.2, WordStart: true},
		{Text: "lo", Start: 0.2, End: 0.4},
		{Text: " world", Start: 0.5, End: 0.9, WordStart: true},
		{Text: ",", Start: 0.9, End: 0.9},
	})
	if len(got) != 2 {
		t.Fatalf("got %d words, want 2: %+v", len(got), got)
	}
	if got[0].Text != "hello" || got[0].Start != 0.0 || got[0].End != 0.4 || got[0].NTokens != 2 {
		t.Errorf("word 0 = %+v", got[0])
	}
	if got[1].Text != "world," || got[1].Start != 0.5 || got[1].End != 0.9 || got[1].NTokens != 2 {
		t.Errorf("word 1 = %+v", got[1])
	}
}

func TestWordsPunctuationNeverStartsWord(t *testing.T) {
	got := Words([]Token{
		{Text: " ok", Start: 1.0, End: 1.2, WordStart: true},
		{Text: " .", Start: 1.2, End: 1.2, WordStart: true},
	})
	if len(got) != 1 {
		t.Fatalf("got %d words, want 1: %+v", len(got), got)
	}
	if got[0].Text != "ok." || got[0].End != 1.2 || got[0].NTokens != 2 {
		t.Errorf("word = %+v", got[0])
	}
}

func TestWordsPunctuationDoesNotMoveEnd(t *testing.T) {
	got := Words([]Token{
		{Text: " ok", Start: 1.0, End: 1.2, WordStart: true},
		{Text: ".", Start: 1.2, End: 1.9},
	})
	if len(got) != 1 || got[0].End != 1.2 {
		t.Errorf("got %+v, want one word ending 1.2", got)
	}
}

func TestWordsLeadingPunctuation(t *testing.T) {
	got := Words([]Token{
		{Text: "¿", Start: 0, End: 0.1},
		{Text: " qué", Start: 0.2, End: 0.5, WordStart: true},
	})
	if len(got) != 2 || got[0].Text != "¿" || got[1].Text != "qué" {
		t.Errorf("got %+v", got)
	}
	got = Words([]Token{
		{Text: " .", Start: 0, End: 0.1, WordStart: true},
		{Text: " hi", Start: 0.2, End: 0.5, WordStart: true},
	})
	if len(got) != 2 || got[0].Text != "." || got[0].End != 0.1 || got[1].Text != "hi" {
		t.Errorf("leading ASCII punctuation: got %+v", got)
	}
}

func TestWordsEmpty(t *testing.T) {
	if got := Words(nil); len(got) != 0 {
		t.Errorf("got %+v", got)
	}
}

// wordChunk builds a chunk of words, each one second long, back to back.
func wordChunk(offset float64, words ...string) Chunk {
	var c Chunk
	c.Offset = offset
	for i, w := range words {
		c.Tokens = append(c.Tokens, Token{
			Text:      " " + w,
			Start:     offset + float64(i),
			End:       offset + float64(i) + 1,
			WordStart: true,
		})
	}
	return c
}

func TestSegmentsSplitOnSentenceEnd(t *testing.T) {
	segs := Segments([]Chunk{wordChunk(0, "Hi.", "there", "now?", "ok")})
	want := []string{" Hi.", " there now?", " ok"}
	if len(segs) != len(want) {
		t.Fatalf("got %d segments, want %d: %+v", len(segs), len(want), segs)
	}
	for i, w := range want {
		if segs[i].Text != w {
			t.Errorf("segment %d text = %q, want %q", i, segs[i].Text, w)
		}
		if segs[i].ID != i {
			t.Errorf("segment %d id = %d", i, segs[i].ID)
		}
	}
	if segs[1].Start != 1 || segs[1].End != 3 || len(segs[1].Words) != 2 {
		t.Errorf("segment 1 = %+v", segs[1])
	}
}

func TestSegmentsCapTenSeconds(t *testing.T) {
	words := make([]string, 30)
	for i := range words {
		words[i] = "w"
	}
	segs := Segments([]Chunk{wordChunk(0, words...)})
	if len(segs) < 3 {
		t.Fatalf("got %d segments, want >= 3", len(segs))
	}
	n := 0
	for _, s := range segs {
		if s.End-s.Start > 10 {
			t.Errorf("segment %d is %.1f s long", s.ID, s.End-s.Start)
		}
		n += len(s.Words)
	}
	if n != 30 {
		t.Errorf("segments hold %d words, want 30", n)
	}
}

func TestSegmentsCapEightyRunes(t *testing.T) {
	words := make([]string, 30)
	for i := range words {
		words[i] = "ăîșțâ"
	}
	// Spread the words out so the time cap never fires.
	var c Chunk
	for i, w := range words {
		c.Tokens = append(c.Tokens, Token{Text: " " + w, Start: float64(i) * 0.1, End: float64(i)*0.1 + 0.1, WordStart: true})
	}
	segs := Segments([]Chunk{c})
	if len(segs) < 2 {
		t.Fatalf("got %d segments, want >= 2", len(segs))
	}
	for _, s := range segs {
		body := strings.TrimPrefix(s.Text, " ")
		if n := utf8.RuneCountInString(body); n > 80 {
			t.Errorf("segment %d has %d runes", s.ID, n)
		}
	}
}

func TestSegmentsLongWordStandsAlone(t *testing.T) {
	long := strings.Repeat("a", 100)
	segs := Segments([]Chunk{{Tokens: []Token{
		{Text: " hi", Start: 0, End: 0.5, WordStart: true},
		{Text: " " + long, Start: 0.5, End: 1, WordStart: true},
		{Text: " yo", Start: 1, End: 1.5, WordStart: true},
	}}})
	if len(segs) != 3 {
		t.Fatalf("got %d segments, want 3: %+v", len(segs), segs)
	}
	if segs[1].Text != " "+long {
		t.Errorf("long word segment = %q", segs[1].Text)
	}
}

func TestSegmentsNeverCrossChunks(t *testing.T) {
	segs := Segments([]Chunk{wordChunk(0, "a", "b"), wordChunk(2, "c", "d")})
	if len(segs) != 2 {
		t.Fatalf("got %d segments, want 2: %+v", len(segs), segs)
	}
	if segs[0].Text != " a b" || segs[1].Text != " c d" || segs[1].ID != 1 {
		t.Errorf("got %+v", segs)
	}
}

func TestSegmentsSkipEmptyChunks(t *testing.T) {
	segs := Segments([]Chunk{{Offset: 0}, wordChunk(1, "a"), {Offset: 5, Text: " "}})
	if len(segs) != 1 || segs[0].ID != 0 {
		t.Errorf("got %+v", segs)
	}
}

func TestSegmentsAvgLogProb(t *testing.T) {
	segs := Segments([]Chunk{{Tokens: []Token{
		{Text: " a", Start: 0, End: 0.5, WordStart: true, LogProb: -0.1},
		{Text: "b", Start: 0.5, End: 1, LogProb: -0.3},
	}}})
	if len(segs) != 1 {
		t.Fatalf("got %d segments", len(segs))
	}
	if math.Abs(segs[0].AvgLogProb-(-0.2)) > 1e-9 {
		t.Errorf("AvgLogProb = %v, want -0.2", segs[0].AvgLogProb)
	}
}

func TestWordsLogProbSum(t *testing.T) {
	got := Words([]Token{
		{Text: " a", WordStart: true, LogProb: -0.1},
		{Text: ".", LogProb: -0.4},
	})
	if len(got) != 1 || math.Abs(got[0].LogProbSum-(-0.5)) > 1e-9 || got[0].NTokens != 2 {
		t.Errorf("got %+v", got)
	}
}

func TestText(t *testing.T) {
	got := Text([]Chunk{{Text: " a b"}, {Text: ""}, {Text: "c "}})
	if got != "a b c" {
		t.Errorf("got %q", got)
	}
}
