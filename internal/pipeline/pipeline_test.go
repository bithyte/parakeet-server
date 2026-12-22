package pipeline

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bithyte/parakeet-server/internal/audio"
	"github.com/bithyte/parakeet-server/internal/engine"
	"github.com/bithyte/parakeet-server/internal/transcript"
)

var chunkCfg = audio.ChunkConfig{ChunkMin: 60, ChunkMax: 120, SilenceDB: -35, SilenceS: 0.3}

func sine(seconds float64) []float32 {
	pcm := make([]float32, int(seconds*audio.SampleRate))
	for i := range pcm {
		pcm[i] = float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/audio.SampleRate))
	}
	return pcm
}

func zeros(seconds float64) []float32 {
	return make([]float32, int(seconds*audio.SampleRate))
}

func concat(parts ...[]float32) []float32 {
	var out []float32
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

type fakeStream struct {
	r       io.Reader
	waitErr error
	mu      sync.Mutex
	closed  int
}

func (s *fakeStream) Read(p []byte) (int, error) { return s.r.Read(p) }
func (s *fakeStream) Wait() error                { return s.waitErr }
func (s *fakeStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed++
	return nil
}

type fakeDecoder struct {
	pcm     []float32
	waitErr error
	stream  *fakeStream
}

func (d *fakeDecoder) Decode(ctx context.Context, path string) (audio.Stream, error) {
	var b bytes.Buffer
	if err := binary.Write(&b, binary.LittleEndian, d.pcm); err != nil {
		return nil, err
	}
	d.stream = &fakeStream{r: &b, waitErr: d.waitErr}
	return d.stream, nil
}

type reply struct {
	text   string
	tokens []transcript.Token
	err    error
}

// fakeEngine hands out one fakeSession and records what it was asked.
type fakeEngine struct {
	replies []reply // scripted per call; the last one repeats
	block   bool    // block until ctx is done

	mu          sync.Mutex
	newSessions int
	closed      int
	lens        []int
}

func (e *fakeEngine) NewSession() (engine.Session, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.newSessions++
	return &fakeSession{e: e}, nil
}

type fakeSession struct{ e *fakeEngine }

func (s *fakeSession) Transcribe(ctx context.Context, pcm []float32) (string, []transcript.Token, error) {
	s.e.mu.Lock()
	call := len(s.e.lens)
	s.e.lens = append(s.e.lens, len(pcm))
	s.e.mu.Unlock()
	if s.e.block {
		<-ctx.Done()
		return "", nil, ctx.Err()
	}
	r := s.e.replies[min(call, len(s.e.replies)-1)]
	return r.text, r.tokens, r.err
}

func (s *fakeSession) Close() {
	s.e.mu.Lock()
	s.e.closed++
	s.e.mu.Unlock()
}

func oneToken() []transcript.Token {
	return []transcript.Token{{Text: " hi", Start: 1.0, End: 1.5, WordStart: true}}
}

func newT(e *fakeEngine, d *fakeDecoder, allowEmpty bool) *Transcriber {
	return &Transcriber{
		Engine:  e,
		Decoder: d,
		Config:  Config{Chunk: chunkCfg, AllowEmpty: allowEmpty, BaseTimeout: 10 * time.Second},
	}
}

func TestRunShiftsTokenTimes(t *testing.T) {
	pcm := concat(sine(79), zeros(1), sine(79), zeros(1), sine(79), zeros(1), sine(10))
	e := &fakeEngine{replies: []reply{{text: "hi", tokens: oneToken()}}}
	res, err := newT(e, &fakeDecoder{pcm: pcm}, false).Run(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if res.Duration != 250 {
		t.Fatalf("duration %v, want 250", res.Duration)
	}
	if len(res.Chunks) < 3 {
		t.Fatalf("got %d chunks, want at least 3", len(res.Chunks))
	}
	var total float64
	for i, c := range res.Chunks {
		if len(c.Tokens) != 1 {
			t.Fatalf("chunk %d has %d tokens", i, len(c.Tokens))
		}
		if got, want := c.Tokens[0].Start, c.Offset+1.0; got != want {
			t.Errorf("chunk %d token start %v, want %v", i, got, want)
		}
		if got, want := c.Tokens[0].End, c.Offset+1.5; got != want {
			t.Errorf("chunk %d token end %v, want %v", i, got, want)
		}
		if math.Abs(c.Offset-total) > 1e-9 {
			t.Errorf("chunk %d offset %v, want %v", i, c.Offset, total)
		}
		total += c.Duration
	}
	if math.Abs(total-250) > 1e-9 {
		t.Errorf("chunk durations sum to %v, want 250", total)
	}
}

func TestRunOneSessionPerRequest(t *testing.T) {
	pcm := concat(sine(79), zeros(1), sine(79), zeros(1), sine(79))
	e := &fakeEngine{replies: []reply{{text: "a", tokens: oneToken()}}}
	d := &fakeDecoder{pcm: pcm}
	if _, err := newT(e, d, false).Run(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if e.newSessions != 1 || e.closed != 1 {
		t.Fatalf("sessions %d closed %d, want 1 and 1", e.newSessions, e.closed)
	}
	if len(e.lens) < 2 {
		t.Fatalf("want several chunks on one session, got %d", len(e.lens))
	}
	if d.stream.closed == 0 {
		t.Fatal("stream not closed")
	}

	e = &fakeEngine{replies: []reply{{text: "a", tokens: oneToken()}, {err: errors.New("boom")}}}
	if _, err := newT(e, &fakeDecoder{pcm: pcm}, false).Run(context.Background(), "x"); err == nil {
		t.Fatal("want error")
	}
	if e.newSessions != 1 || e.closed != 1 {
		t.Fatalf("on error: sessions %d closed %d, want 1 and 1", e.newSessions, e.closed)
	}
}

func TestRunEmptyAudioIsInputError(t *testing.T) {
	e := &fakeEngine{}
	_, err := newT(e, &fakeDecoder{}, false).Run(context.Background(), "x")
	var ie *InputError
	if !errors.As(err, &ie) || ie.Msg != "audio is empty" {
		t.Fatalf("got %v, want InputError audio is empty", err)
	}
	if e.newSessions != 0 {
		t.Fatalf("session opened for empty audio")
	}
}

// procErr runs a shell snippet and returns its *exec.ExitError wrapped the
// way audio.FFmpeg wraps it, with a stderr tail after the cause.
func procErr(t *testing.T, script string) error {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	err := exec.Command("sh", "-c", script).Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("sh -c %q: %v, want an ExitError", script, err)
	}
	return fmt.Errorf("%w: /tmp/parakeet-1/input.webm: Invalid data found", err)
}

// exitErr is a decoder that exited on its own with status 1.
func exitErr(t *testing.T) error { return procErr(t, "exit 1") }

// killedErr is a decoder killed by SIGKILL.
func killedErr(t *testing.T) error {
	if runtime.GOOS == "windows" {
		t.Skip("no signals on Windows")
	}
	return procErr(t, "kill -9 $$")
}

func TestCrashStatus(t *testing.T) {
	for code, want := range map[int]bool{
		0: false, 1: false, 255: false,
		-1:          false, // signal on Unix, handled by Exited
		-2:          false, // ffmpeg's AVERROR(ENOENT)
		-1094995529: false, // ffmpeg's AVERROR_INVALIDDATA
		-1073741819: true,  // 0xC0000005, access violation
		-1073740791: true,  // 0xC0000409, stack buffer overrun
	} {
		if got := crashStatus(code); got != want {
			t.Errorf("crashStatus(%d) = %v, want %v", code, got, want)
		}
		// os.ProcessState reports the unsigned value on 64-bit Windows.
		if got := crashStatus(int(uint32(code))); got != want {
			t.Errorf("crashStatus(%#x) = %v, want %v", uint32(code), got, want)
		}
	}
}

func TestRunUndecodableIsInputError(t *testing.T) {
	d := &fakeDecoder{waitErr: exitErr(t)}
	_, err := newT(&fakeEngine{}, d, false).Run(context.Background(), "x")
	var ie *InputError
	if !errors.As(err, &ie) || ie.Msg != "could not decode audio" {
		t.Fatalf("got %v, want InputError could not decode audio", err)
	}
	if !strings.Contains(err.Error(), "Invalid data found") {
		t.Fatalf("decoder detail missing from Error(): %q", err)
	}
}

func TestRunLateDecoderKillIsServerError(t *testing.T) {
	d := &fakeDecoder{pcm: sine(5), waitErr: killedErr(t)}
	e := &fakeEngine{replies: []reply{{text: "hi", tokens: oneToken()}}}
	res, err := newT(e, d, false).Run(context.Background(), "x")
	if err == nil {
		t.Fatalf("got partial result %+v, want error", res)
	}
	var ie *InputError
	if errors.As(err, &ie) {
		t.Fatalf("want plain error, got InputError %v", err)
	}
	if len(res.Chunks) != 0 {
		t.Fatalf("result not discarded: %+v", res)
	}
}

func TestRunLateDecodeErrorKeepsPartialText(t *testing.T) {
	d := &fakeDecoder{pcm: sine(5), waitErr: exitErr(t)}
	e := &fakeEngine{replies: []reply{{text: "hi", tokens: oneToken()}}}
	tr := newT(e, d, false)
	var logged []string
	tr.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	res, err := tr.Run(context.Background(), "x")
	if err != nil {
		t.Fatalf("got %v, want partial result", err)
	}
	if got := transcript.Text(res.Chunks); got != "hi" {
		t.Fatalf("text %q, want hi", got)
	}
	if res.Duration != 5 {
		t.Fatalf("duration %v, want 5", res.Duration)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "Invalid data found") || strings.Contains(logged[0], "hi") {
		t.Fatalf("want one log line with the decoder error and no text, got %q", logged)
	}
}

func TestRunEngineErrorNoPartialText(t *testing.T) {
	pcm := concat(sine(79), zeros(1), sine(79), zeros(1), sine(20))
	e := &fakeEngine{replies: []reply{{text: "first", tokens: oneToken()}, {err: errors.New("boom")}}}
	res, err := newT(e, &fakeDecoder{pcm: pcm}, false).Run(context.Background(), "x")
	if err == nil {
		t.Fatal("want error")
	}
	if len(res.Chunks) != 0 || transcript.Text(res.Chunks) != "" {
		t.Fatalf("partial result returned: %+v", res)
	}
}

func TestRunLoudEmptyChunkFails(t *testing.T) {
	e := &fakeEngine{replies: []reply{{text: ""}}}
	res, err := newT(e, &fakeDecoder{pcm: sine(30)}, false).Run(context.Background(), "x")
	if err == nil {
		t.Fatal("want error for loud audio with no text")
	}
	var ie *InputError
	if errors.As(err, &ie) {
		t.Fatalf("want plain error, got InputError %v", err)
	}
	if !strings.Contains(err.Error(), "chunk at 0.0 s produced no text") {
		t.Fatalf("unexpected message %q", err)
	}
	if len(res.Chunks) != 0 {
		t.Fatalf("result not discarded: %+v", res)
	}

	res, err = newT(e, &fakeDecoder{pcm: sine(30)}, true).Run(context.Background(), "x")
	if err != nil {
		t.Fatalf("AllowEmpty: %v", err)
	}
	if res.EmptyChunks != 1 || len(res.Chunks) != 1 || len(res.Chunks[0].Tokens) != 0 {
		t.Fatalf("AllowEmpty result: %+v", res)
	}
}

func TestRunSilenceOnlyIsOK(t *testing.T) {
	e := &fakeEngine{replies: []reply{{text: ""}}}
	res, err := newT(e, &fakeDecoder{pcm: zeros(600)}, false).Run(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if transcript.Text(res.Chunks) != "" {
		t.Fatalf("text %q, want empty", transcript.Text(res.Chunks))
	}
	if len(res.Chunks) < 5 || res.EmptyChunks != len(res.Chunks) {
		t.Fatalf("chunks %d empty %d", len(res.Chunks), res.EmptyChunks)
	}
	if res.Duration != 600 {
		t.Fatalf("duration %v", res.Duration)
	}
	for i, n := range e.lens {
		if n > int(chunkCfg.ChunkMax*audio.SampleRate) {
			t.Fatalf("chunk %d has %d samples, over ChunkMax", i, n)
		}
	}
}

func TestRunChunkDeadline(t *testing.T) {
	e := &fakeEngine{block: true}
	tr := newT(e, &fakeDecoder{pcm: sine(0.1)}, false) // deadline is BaseTimeout plus 0.1 s
	tr.Config.BaseTimeout = 50 * time.Millisecond
	start := time.Now()
	_, err := tr.Run(context.Background(), "x")
	if err == nil {
		t.Fatal("want error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}

func TestRunCancel(t *testing.T) {
	e := &fakeEngine{block: true}
	d := &fakeDecoder{pcm: sine(5)}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, err := newT(e, d, false).Run(ctx, "x")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	var ie *InputError
	if errors.As(err, &ie) {
		t.Fatal("cancel must not be an InputError")
	}
	if d.stream.closed == 0 {
		t.Fatal("stream not closed")
	}
	if e.closed != 1 {
		t.Fatalf("session closed %d times", e.closed)
	}
}

func TestRunCancelWithDecodeFailureIsNotInputError(t *testing.T) {
	d := &fakeDecoder{waitErr: errors.New("signal: killed")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := newT(&fakeEngine{}, d, false).Run(ctx, "x")
	var ie *InputError
	if errors.As(err, &ie) || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want wrapped context.Canceled", err)
	}
}

func TestRunRetriesEmptyChunkShifted(t *testing.T) {
	e := &fakeEngine{replies: []reply{{text: ""}, {text: "hi", tokens: oneToken()}}}
	res, err := newT(e, &fakeDecoder{pcm: sine(30)}, false).Run(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{30 * audio.SampleRate, 29*audio.SampleRate + audio.SampleRate/2}; fmt.Sprint(e.lens) != fmt.Sprint(want) {
		t.Fatalf("transcribe lengths %v, want %v", e.lens, want)
	}
	if res.EmptyChunks != 0 || len(res.Chunks) != 1 || res.Chunks[0].Text != "hi" {
		t.Fatalf("result %+v", res)
	}
	if c := res.Chunks[0]; c.Offset != 0 || c.Duration != 30 {
		t.Fatalf("chunk offset/duration %v/%v, want 0/30", c.Offset, c.Duration)
	}
	if tok := res.Chunks[0].Tokens[0]; tok.Start != 1.5 || tok.End != 2.0 {
		t.Fatalf("token times %v-%v, want 1.5-2.0", tok.Start, tok.End)
	}
}

func TestRunEmptyRetryStillFails(t *testing.T) {
	e := &fakeEngine{replies: []reply{{text: ""}}}
	_, err := newT(e, &fakeDecoder{pcm: sine(30)}, false).Run(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "chunk at 0.0 s produced no text") {
		t.Fatalf("err %v", err)
	}
	if len(e.lens) != 2 {
		t.Fatalf("%d transcribe calls, want 2", len(e.lens))
	}
}

func TestRunNoRetryForQuietEmptyChunk(t *testing.T) {
	e := &fakeEngine{replies: []reply{{text: ""}}}
	if _, err := newT(e, &fakeDecoder{pcm: zeros(30)}, false).Run(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if len(e.lens) != 1 {
		t.Fatalf("%d transcribe calls, want 1", len(e.lens))
	}
}
