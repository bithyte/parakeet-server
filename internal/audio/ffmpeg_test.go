package audio

import (
	"context"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func needFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
}

// makeInput runs ffmpeg with args to create name in a temp dir and returns
// its path.
func makeInput(t *testing.T, name string, args ...string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), name)
	full := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}, args...)
	full = append(full, out)
	if b, err := exec.Command("ffmpeg", full...).CombinedOutput(); err != nil {
		t.Fatalf("generate %s: %v: %s", name, err, b)
	}
	return out
}

// decodeAll decodes path and returns the number of float32 samples read and
// the Wait error.
func decodeAll(t *testing.T, path string) (int, error) {
	t.Helper()
	s, err := FFmpeg{}.Decode(context.Background(), path)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	defer s.Close()
	n, err := io.Copy(io.Discard, s)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return int(n / 4), s.Wait()
}

func wantSamples(t *testing.T, got, want, tol int) {
	t.Helper()
	if got < want-tol || got > want+tol {
		t.Fatalf("got %d samples, want %d +/- %d", got, want, tol)
	}
}

const sine2s = "sine=frequency=440:duration=2:sample_rate=48000"

func TestDecodeStereo48k(t *testing.T) {
	needFFmpeg(t)
	p := makeInput(t, "a.wav", "-f", "lavfi", "-i", sine2s, "-ac", "2")
	n, err := decodeAll(t, p)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	wantSamples(t, n, 2*SampleRate, 160)
}

func TestDecode8bitWav(t *testing.T) {
	needFFmpeg(t)
	p := makeInput(t, "a.wav", "-f", "lavfi", "-i", sine2s, "-c:a", "pcm_u8")
	n, err := decodeAll(t, p)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	wantSamples(t, n, 2*SampleRate, 160)
}

func TestDecodeVideoWithAudio(t *testing.T) {
	needFFmpeg(t)
	p := makeInput(t, "a.mp4",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=128x96:rate=10",
		"-f", "lavfi", "-i", sine2s,
		"-c:v", "mpeg4", "-c:a", "aac", "-shortest")
	n, err := decodeAll(t, p)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	wantSamples(t, n, 2*SampleRate, 2000)
}

func TestDecodeVideoNoAudio(t *testing.T) {
	needFFmpeg(t)
	p := makeInput(t, "a.mp4",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=128x96:rate=10",
		"-c:v", "mpeg4")
	n, err := decodeAll(t, p)
	if n != 0 {
		t.Fatalf("read %d samples, want 0", n)
	}
	if err == nil {
		t.Fatal("Wait() = nil, want error")
	}
}

func TestDecodeGarbage(t *testing.T) {
	needFFmpeg(t)
	b := make([]byte, 1024)
	rand.New(rand.NewSource(1)).Read(b)
	p := filepath.Join(t.TempDir(), "x.webm")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := decodeAll(t, p)
	if n != 0 {
		t.Fatalf("read %d samples, want 0", n)
	}
	if err == nil {
		t.Fatal("Wait() = nil, want error")
	}
	if len(err.Error()) == 0 {
		t.Fatal("empty error")
	}
}

func TestDecodeCloseKills(t *testing.T) {
	needFFmpeg(t)
	p := makeInput(t, "long.wav", "-f", "lavfi", "-i", "sine=frequency=440:duration=60:sample_rate=16000")
	before := runtime.NumGoroutine()
	start := time.Now()
	s, err := FFmpeg{}.Decode(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(s, make([]byte, 1024)); err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v, want < 2s", d)
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutines: %d before, %d after", before, after)
	}
}

func TestDecodeMissingBinary(t *testing.T) {
	_, err := FFmpeg{Path: "/nonexistent/ffmpeg"}.Decode(context.Background(), "x.wav")
	if err == nil {
		t.Fatal("want error")
	}
}

func TestCheckWorkingFFmpeg(t *testing.T) {
	needFFmpeg(t)
	if err := (FFmpeg{}).Check(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The test binary stands in for a broken ffmpeg: it doesn't know -version, so
// it exits 2 with the reason on the first stderr line and its usage after it.
func TestCheckBrokenFFmpeg(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	err = FFmpeg{Path: exe}.Check(context.Background())
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	for _, want := range []string{exe, "exit status 2", "flag provided but not defined: -version"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "\n") {
		t.Errorf("error is more than one line: %q", msg)
	}
}

func TestTailBuffer(t *testing.T) {
	tb := &tailBuffer{max: 5}
	tb.Write([]byte("abc"))
	tb.Write([]byte("defgh"))
	if got := tb.String(); got != "defgh" {
		t.Fatalf("got %q", got)
	}
	tb.Write([]byte("0123456789"))
	if got := tb.String(); got != "56789" {
		t.Fatalf("got %q", got)
	}
}
