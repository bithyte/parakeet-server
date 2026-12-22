package audio

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
)

// stderrTail is how many bytes of ffmpeg's stderr are kept for error messages.
const stderrTail = 300

// Decoder turns an input file into a stream of 16 kHz mono float32 PCM.
type Decoder interface {
	Decode(ctx context.Context, path string) (Stream, error)
}

// Stream is little-endian float32 mono 16 kHz PCM. Wait, called after
// reading to EOF, returns ffmpeg's exit error with the tail of its stderr.
// Close kills ffmpeg if it is still running and is safe to call twice.
type Stream interface {
	io.Reader
	Wait() error
	Close() error
}

// FFmpeg decodes with an ffmpeg subprocess. An empty Path means "ffmpeg"
// from PATH.
type FFmpeg struct{ Path string }

// Check runs "ffmpeg -version", which fails when the binary is there but can't
// start, a missing shared library for example. The error has the first line of
// stderr, where the dynamic loader names the library.
func (f FFmpeg) Check(ctx context.Context) error {
	bin := f.bin()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "-version")
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	reason, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
	if reason = strings.TrimSpace(reason); reason != "" {
		return fmt.Errorf("%s doesn't run: %w: %s", bin, err, reason)
	}
	return fmt.Errorf("%s doesn't run: %w", bin, err)
}

func (f FFmpeg) bin() string {
	if f.Path == "" {
		return "ffmpeg"
	}
	return f.Path
}

// Decode starts ffmpeg on path. The subprocess is killed when ctx is done.
func (f FFmpeg) Decode(ctx context.Context, path string) (Stream, error) {
	cmd := exec.CommandContext(ctx, f.bin(),
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-i", path, "-vn", "-ac", "1", "-ar", "16000", "-f", "f32le", "-")
	cmd.Stdin = nil // /dev/null, never the parent's stdin
	stderr := &tailBuffer{max: stderrTail}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	return &ffmpegStream{cmd: cmd, out: out, stderr: stderr}, nil
}

type ffmpegStream struct {
	cmd    *exec.Cmd
	out    io.ReadCloser
	stderr *tailBuffer

	once    sync.Once
	waitErr error
}

func (s *ffmpegStream) Read(p []byte) (int, error) { return s.out.Read(p) }

// reap waits for the process exactly once and remembers the result.
func (s *ffmpegStream) reap() error {
	s.once.Do(func() {
		if err := s.cmd.Wait(); err != nil {
			s.waitErr = err
			if tail := strings.TrimSpace(s.stderr.String()); tail != "" {
				s.waitErr = fmt.Errorf("%w: %s", err, tail)
			}
		}
	})
	return s.waitErr
}

func (s *ffmpegStream) Wait() error { return s.reap() }

// Close kills ffmpeg if it is still running and reaps it.
func (s *ffmpegStream) Close() error {
	// Kill before reaping so an unread, blocked ffmpeg cannot hang Wait.
	// Killing an already exited process is harmless.
	_ = s.cmd.Process.Kill()
	s.reap()
	return nil
}

// tailBuffer is an io.Writer that keeps only the last max bytes written.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
