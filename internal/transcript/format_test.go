package transcript

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

var update = flag.Bool("update", false, "rewrite golden files")

// fixture returns two chunks, offsets 0 and 120, the second with Romanian
// words carrying diacritics. Token times are absolute.
func fixture() []Chunk {
	return []Chunk{
		{
			Offset: 0, Duration: 4,
			Text: " Hi.",
			Tokens: []Token{
				{Text: " Hi", Start: 0.0, End: 3.2, WordStart: true, LogProb: -0.1},
				{Text: ".", Start: 3.2, End: 3.2, LogProb: -0.3},
			},
		},
		{
			Offset: 120, Duration: 6,
			Text: " Bună ziua. Mulțumesc frumos, șoaptă.",
			Tokens: []Token{
				{Text: " Bun", Start: 120.0, End: 120.2, WordStart: true, LogProb: -0.2},
				{Text: "ă", Start: 120.2, End: 120.4, LogProb: -0.1},
				{Text: " ziua", Start: 120.5, End: 121.0, WordStart: true, LogProb: -0.4},
				{Text: ".", Start: 121.0, End: 121.0, LogProb: -0.2},
				{Text: " Mulțumesc", Start: 122.1234, End: 123.0, WordStart: true, LogProb: -0.5},
				{Text: " frumos", Start: 123.1, End: 123.7, WordStart: true, LogProb: -0.3},
				{Text: ",", Start: 123.7, End: 123.7, LogProb: -0.1},
				{Text: " șoaptă", Start: 123.8, End: 124.5, WordStart: true, LogProb: -0.2},
				{Text: ".", Start: 124.5, End: 124.5, LogProb: -0.2},
			},
		},
	}
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s mismatch\n got: %q\nwant: %q", name, got, want)
	}
}

func render(t *testing.T, chunks []Chunk, o Options) ([]byte, string) {
	t.Helper()
	body, ct, err := Render(chunks, o)
	if err != nil {
		t.Fatalf("Render(%q): %v", o.Format, err)
	}
	return body, ct
}

func TestRenderJSON(t *testing.T) {
	body, ct := render(t, fixture(), Options{Format: "json"})
	if ct != "application/json; charset=utf-8" {
		t.Errorf("content type = %q", ct)
	}
	if bytes.Contains(body, []byte(`\u`)) || !utf8.Valid(body) || !bytes.Contains(body, []byte("Mulțumesc")) {
		t.Errorf("non-ASCII not kept as UTF-8: %s", body)
	}
	if bytes.HasSuffix(body, []byte("\n")) {
		t.Errorf("trailing newline: %q", body)
	}
	golden(t, "json.golden", body)
}

func TestRenderJSONNoHTMLEscape(t *testing.T) {
	body, _ := render(t, []Chunk{{Text: " a < b & c > d"}}, Options{Format: "json"})
	if string(body) != `{"text":"a < b & c > d"}` {
		t.Errorf("body = %s", body)
	}
}

func TestRenderText(t *testing.T) {
	body, ct := render(t, fixture(), Options{Format: "text"})
	if ct != "text/plain; charset=utf-8" {
		t.Errorf("content type = %q", ct)
	}
	if !bytes.HasSuffix(body, []byte("\n")) || bytes.HasSuffix(body, []byte("\n\n")) {
		t.Errorf("want exactly one trailing newline: %q", body)
	}
	golden(t, "text.golden", body)
}

func TestRenderVerboseJSON(t *testing.T) {
	body, ct := render(t, fixture(), Options{Format: "verbose_json", Duration: 126.0004})
	if ct != "application/json; charset=utf-8" {
		t.Errorf("content type = %q", ct)
	}
	if bytes.Contains(body, []byte(`"words"`)) {
		t.Errorf("words key present without Words option: %s", body)
	}
	var v struct {
		Task     string
		Language string
		Duration float64
		Segments []struct {
			ID    int
			Seek  int
			Text  string
			Start float64
		}
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	if v.Task != "transcribe" || v.Language != "unknown" || v.Duration != 126 || len(v.Segments) != 3 {
		t.Errorf("decoded = %+v", v)
	}
	if v.Segments[2].Text != " Mulțumesc frumos, șoaptă." || v.Segments[2].Start != 122.123 {
		t.Errorf("segment 2 = %+v", v.Segments[2])
	}
	golden(t, "verbose_json.golden", body)
}

func TestRenderVerboseJSONLanguage(t *testing.T) {
	body, _ := render(t, fixture(), Options{Format: "verbose_json", Language: "ro"})
	if !bytes.Contains(body, []byte(`"language":"ro"`)) {
		t.Errorf("language not echoed: %s", body)
	}
}

func TestRenderVerboseJSONWords(t *testing.T) {
	body, _ := render(t, fixture(), Options{Format: "verbose_json", Words: true, Language: "ro", Duration: 126})
	var v struct {
		Words []struct {
			Word       string
			Start, End float64
		}
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Words) != 6 {
		t.Fatalf("got %d words: %+v", len(v.Words), v.Words)
	}
	if v.Words[0].Word != "Hi." || v.Words[1].Start < 120 || v.Words[5].Word != "șoaptă." {
		t.Errorf("words = %+v", v.Words)
	}
	golden(t, "verbose_json_words.golden", body)
}

func TestRenderSRT(t *testing.T) {
	body, ct := render(t, fixture(), Options{Format: "srt"})
	if ct != "text/plain; charset=utf-8" {
		t.Errorf("content type = %q", ct)
	}
	if !strings.HasPrefix(string(body), "1\n00:00:00,000 --> 00:00:03,200\nHi.\n\n2\n00:02:00,000 --> ") {
		t.Errorf("body = %q", body)
	}
	if !utf8.Valid(body) {
		t.Errorf("invalid UTF-8")
	}
	golden(t, "srt.golden", body)
}

func TestRenderVTT(t *testing.T) {
	body, ct := render(t, fixture(), Options{Format: "vtt"})
	if ct != "text/vtt; charset=utf-8" {
		t.Errorf("content type = %q", ct)
	}
	if !strings.HasPrefix(string(body), "WEBVTT\n\n00:00:00.000 --> 00:00:03.200\nHi.\n\n00:02:00.000 --> ") {
		t.Errorf("body = %q", body)
	}
	golden(t, "vtt.golden", body)
}

func TestRenderLongTimestamp(t *testing.T) {
	chunks := []Chunk{{Tokens: []Token{
		{Text: " late", Start: 3600*100 + 61.5, End: 3600*100 + 62, WordStart: true},
		{Text: ".", Start: 3600*100 + 62, End: 3600*100 + 62},
	}}}
	srt, _ := render(t, chunks, Options{Format: "srt"})
	if !strings.Contains(string(srt), "100:01:01,500 --> 100:01:02,000") {
		t.Errorf("srt = %q", srt)
	}
	vtt, _ := render(t, chunks, Options{Format: "vtt"})
	if !strings.Contains(string(vtt), "100:01:01.500 --> 100:01:02.000") {
		t.Errorf("vtt = %q", vtt)
	}
}

func TestRenderEmpty(t *testing.T) {
	cases := []struct{ format, want string }{
		{"json", `{"text":""}`},
		{"text", "\n"},
		{"srt", ""},
		{"vtt", "WEBVTT\n\n"},
	}
	for _, c := range cases {
		body, _ := render(t, nil, Options{Format: c.format})
		if string(body) != c.want {
			t.Errorf("%s: body = %q, want %q", c.format, body, c.want)
		}
	}
	body, _ := render(t, nil, Options{Format: "verbose_json", Words: true})
	for _, want := range []string{`"text":""`, `"segments":[]`, `"words":[]`} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("verbose_json missing %s: %s", want, body)
		}
	}
	golden(t, "verbose_json_empty.golden", body)
}

func TestRenderUnknownFormat(t *testing.T) {
	for _, f := range []string{"", "xml", "JSON"} {
		if _, _, err := Render(fixture(), Options{Format: f}); err == nil {
			t.Errorf("format %q: want error", f)
		}
	}
}

func TestValidFormat(t *testing.T) {
	for _, f := range []string{"json", "text", "verbose_json", "srt", "vtt"} {
		if !ValidFormat(f) {
			t.Errorf("ValidFormat(%q) = false", f)
		}
	}
	for _, f := range []string{"", "xml", "JSON", "diarized_json"} {
		if ValidFormat(f) {
			t.Errorf("ValidFormat(%q) = true", f)
		}
	}
}
