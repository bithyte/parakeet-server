//go:build cgo

package parakeet

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bithyte/parakeet-server/internal/engine"
)

// Tests need PARAKEET_MODEL (a ggml Parakeet model) and, for audio tests,
// PARAKEET_JFK (whisper.cpp's samples/jfk.wav). PARAKEET_TEST_CPU=1 loads
// the model with UseGPU false.

var (
	sharedOnce  sync.Once
	sharedModel *Model
	sharedErr   error
)

func testOptions() Options {
	return Options{Threads: 4, UseGPU: os.Getenv("PARAKEET_TEST_CPU") != "1"}
}

func model(t *testing.T) *Model {
	t.Helper()
	path := os.Getenv("PARAKEET_MODEL")
	if path == "" {
		t.Skip("PARAKEET_MODEL not set")
	}
	sharedOnce.Do(func() { sharedModel, sharedErr = Load(path, testOptions()) })
	if sharedErr != nil {
		t.Fatalf("Load: %v", sharedErr)
	}
	return sharedModel
}

func jfk(t *testing.T) []float32 {
	t.Helper()
	path := os.Getenv("PARAKEET_JFK")
	if path == "" {
		t.Skip("PARAKEET_JFK not set")
	}
	pcm, err := readWAV(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return pcm
}

// readWAV reads a 16-bit PCM mono 16 kHz WAV file.
func readWAV(path string) ([]float32, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, errors.New("not a RIFF/WAVE file")
	}
	var fmtOK bool
	for p := 12; p+8 <= len(b); {
		id := string(b[p : p+4])
		n := int(binary.LittleEndian.Uint32(b[p+4 : p+8]))
		body := b[p+8 : min(p+8+n, len(b))]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, errors.New("short fmt chunk")
			}
			format := binary.LittleEndian.Uint16(body[0:2])
			channels := binary.LittleEndian.Uint16(body[2:4])
			rate := binary.LittleEndian.Uint32(body[4:8])
			bits := binary.LittleEndian.Uint16(body[14:16])
			if format != 1 || channels != 1 || rate != 16000 || bits != 16 {
				return nil, errors.New("want 16-bit PCM mono 16 kHz")
			}
			fmtOK = true
		case "data":
			if !fmtOK {
				return nil, errors.New("data before fmt")
			}
			pcm := make([]float32, len(body)/2)
			for i := range pcm {
				pcm[i] = float32(int16(binary.LittleEndian.Uint16(body[2*i:]))) / 32768
			}
			return pcm, nil
		}
		p += 8 + n + n%2
	}
	return nil, errors.New("no data chunk")
}

func newSession(t *testing.T) engine.Session {
	t.Helper()
	s, err := model(t).NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

const jfkPhrase = "ask not what your country can do for you"

func TestLoadAndInfo(t *testing.T) {
	m := model(t)
	if Version() == "" {
		t.Error("Version() empty")
	}
	if got := m.AudioCtx(); got != 5000 {
		t.Errorf("AudioCtx() = %d, want 5000", got)
	}
	devs := Devices()
	if len(devs) == 0 {
		t.Error("Devices() empty")
	}
	t.Logf("version %s, devices %q, system %s", Version(), devs, SystemInfo())
}

func TestTranscribeJFK(t *testing.T) {
	pcm := jfk(t)
	s := newSession(t)
	text, toks, err := s.Transcribe(context.Background(), pcm)
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	t.Logf("text %q", text)
	for _, tk := range toks {
		t.Logf("%q word_start=%v %.2f-%.2f logprob=%.3f", tk.Text, tk.WordStart, tk.Start, tk.End, tk.LogProb)
	}
	if !strings.Contains(strings.ToLower(text), jfkPhrase) {
		t.Errorf("text %q does not contain %q", text, jfkPhrase)
	}
	if len(toks) == 0 {
		t.Fatal("no tokens")
	}
	if toks[0].Start >= 1.5 {
		t.Errorf("first token Start = %.2f, want < 1.5", toks[0].Start)
	}
	if end := toks[len(toks)-1].End; end < 9 || end > 11.5 {
		t.Errorf("last token End = %.2f, want in [9, 11.5] (audio is %.2f s)", end, float64(len(pcm))/16000)
	}
	for i, tk := range toks {
		if tk.Start > tk.End {
			t.Errorf("token %d %q: Start %.2f > End %.2f", i, tk.Text, tk.Start, tk.End)
		}
		if strings.TrimSpace(tk.Text) == "" {
			t.Errorf("token %d is blank: %q", i, tk.Text)
		}
		if tk.WordStart != strings.HasPrefix(tk.Text, " ") {
			t.Errorf("token %d %q: WordStart %v disagrees with leading space", i, tk.Text, tk.WordStart)
		}
		if math.IsNaN(tk.LogProb) || tk.LogProb > 0 {
			t.Errorf("token %d %q: LogProb %v", i, tk.Text, tk.LogProb)
		}
	}
}

func TestTranscribeSilence(t *testing.T) {
	s := newSession(t)
	text, toks, err := s.Transcribe(context.Background(), make([]float32, 16000))
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if text != "" || len(toks) != 0 {
		t.Errorf("silence gave text %q, %d tokens", text, len(toks))
	}
}

func TestTranscribeTiny(t *testing.T) {
	s := newSession(t)
	for _, n := range []int{10, 0} {
		pcm := make([]float32, n)
		for i := range pcm {
			pcm[i] = 0.1
		}
		text, _, err := s.Transcribe(context.Background(), pcm)
		if err != nil {
			t.Errorf("%d samples: %v", n, err)
		}
		if text != "" {
			t.Errorf("%d samples: text %q", n, text)
		}
	}
}

func TestAbort(t *testing.T) {
	one := jfk(t)
	s := newSession(t)
	pcm := make([]float32, 0, 60*16000)
	for len(pcm) < 60*16000 {
		pcm = append(pcm, one[:min(len(one), 60*16000-len(pcm))]...)
	}

	start := time.Now()
	if _, _, err := s.Transcribe(context.Background(), pcm); err != nil {
		t.Fatalf("uncancelled Transcribe: %v", err)
	}
	full := time.Since(start)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	start = time.Now()
	_, _, err := s.Transcribe(ctx, pcm)
	aborted := time.Since(start)
	t.Logf("uncancelled %v, cancelled after 200 ms returned in %v", full, aborted)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want one wrapping context.Canceled", err)
	}
	if aborted >= full {
		t.Errorf("cancelled run took %v, uncancelled %v", aborted, full)
	}

	// The session is usable after an abort.
	text, _, err := s.Transcribe(context.Background(), one)
	if err != nil || !strings.Contains(strings.ToLower(text), jfkPhrase) {
		t.Errorf("after abort: text %q, err %v", text, err)
	}
}

func TestTranscribeCancelledBefore(t *testing.T) {
	s := newSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.Transcribe(ctx, make([]float32, 16000)); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestTwoChunksOneSession(t *testing.T) {
	pcm := jfk(t)
	s := newSession(t)
	first, _, err := s.Transcribe(context.Background(), pcm)
	if err != nil {
		t.Fatal(err)
	}
	if text, _, err := s.Transcribe(context.Background(), make([]float32, 16000)); err != nil || text != "" {
		t.Fatalf("silence: text %q, err %v", text, err)
	}
	second, _, err := s.Transcribe(context.Background(), pcm)
	if err != nil {
		t.Fatal(err)
	}
	if first != second || !strings.Contains(strings.ToLower(first), jfkPhrase) {
		t.Errorf("first %q, second %q", first, second)
	}
}

func TestCloseIdempotent(t *testing.T) {
	path := os.Getenv("PARAKEET_MODEL")
	if path == "" {
		t.Skip("PARAKEET_MODEL not set")
	}
	m, err := Load(path, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	s, err := m.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s.Close()
	if _, _, err := s.Transcribe(context.Background(), make([]float32, 16000)); err == nil {
		t.Error("Transcribe after Close: no error")
	}
	m.Close()
	m.Close()
	if _, err := m.NewSession(); err == nil {
		t.Error("NewSession after Close: no error")
	}
}
