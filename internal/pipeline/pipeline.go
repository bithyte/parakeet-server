// Package pipeline decodes an input file, splits it into chunks and runs each
// chunk through the engine.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strings"
	"time"

	"github.com/bithyte/parakeet-server/internal/audio"
	"github.com/bithyte/parakeet-server/internal/engine"
	"github.com/bithyte/parakeet-server/internal/transcript"
)

// Config tunes a Transcriber. Each chunk gets BaseTimeout plus its own
// duration to finish.
type Config struct {
	Chunk       audio.ChunkConfig
	AllowEmpty  bool
	BaseTimeout time.Duration
}

// Transcriber runs the decode, chunk, transcribe loop.
type Transcriber struct {
	Engine  engine.Engine
	Decoder audio.Decoder
	Config  Config
	// Logf logs a decoder failure that is tolerated. Nil means log.Printf.
	Logf func(format string, args ...any)
}

// Result is the transcript of a whole input. Duration is in seconds.
type Result struct {
	Duration    float64
	Chunks      []transcript.Chunk
	EmptyChunks int
}

// InputError means the input itself is unusable (HTTP 400). Msg is safe to
// send to the client; Err, when set, is the detail for the log only (it may
// hold ffmpeg's stderr, which names server paths).
type InputError struct {
	Msg string
	Err error
}

func (e *InputError) Error() string {
	if e.Err != nil {
		return e.Msg + ": " + e.Err.Error()
	}
	return e.Msg
}

func (e *InputError) Unwrap() error { return e.Err }

// Run transcribes the file at path. On any error the Result is zero. A
// decoder that exits with an error status after producing audio (a truncated
// or corrupt upload) is not an error: the failure is logged and the text of
// the audio decoded so far is returned. A decoder that dies any other way
// after producing audio (killed by a signal) is an error.
func (t *Transcriber) Run(ctx context.Context, path string) (Result, error) {
	stream, err := t.Decoder.Decode(ctx, path)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, fmt.Errorf("decode: %w", ctx.Err())
		}
		return Result{}, fmt.Errorf("decode: %w", err)
	}
	defer stream.Close()

	chunker := audio.NewChunker(stream, t.Config.Chunk)
	var sess engine.Session // opened with the first chunk
	defer func() {
		if sess != nil {
			sess.Close()
		}
	}()

	var res Result
	for {
		chunk, err := chunker.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return Result{}, fmt.Errorf("decode: %w", ctx.Err())
			}
			return Result{}, fmt.Errorf("read audio: %w", err)
		}
		if sess == nil {
			if sess, err = t.Engine.NewSession(); err != nil {
				sess = nil
				return Result{}, fmt.Errorf("new session: %w", err)
			}
		}
		c, err := t.transcribe(ctx, sess, chunk)
		if err != nil {
			return Result{}, err
		}
		if isEmpty(c) && audio.SuspiciousEmpty(chunk.PCM, t.Config.Chunk.SilenceDB) {
			// The decoder sometimes returns nothing for clear speech depending
			// on where the chunk starts; a later start often recovers it.
			retry := audio.Chunk{Offset: chunk.Offset + retryShift, PCM: chunk.PCM[retryShift*audio.SampleRate:]}
			r, err := t.transcribe(ctx, sess, retry)
			if err != nil {
				return Result{}, err
			}
			if !isEmpty(r) {
				r.Offset, r.Duration = c.Offset, c.Duration
				c = r
			} else if !t.Config.AllowEmpty {
				return Result{}, fmt.Errorf("chunk at %.1f s produced no text", chunk.Offset)
			}
		}
		if isEmpty(c) {
			res.EmptyChunks++
		}
		res.Chunks = append(res.Chunks, c)
	}

	waitErr := stream.Wait()
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("decode: %w", err)
	}
	switch samples := chunker.Samples(); {
	case samples == 0 && waitErr != nil:
		return Result{}, &InputError{Msg: "could not decode audio", Err: waitErr}
	case samples == 0:
		return Result{}, &InputError{Msg: "audio is empty"}
	case waitErr != nil && !exitedWithStatus(waitErr):
		return Result{}, fmt.Errorf("decoder died after %.1f s of audio: %w", float64(samples)/audio.SampleRate, waitErr)
	case waitErr != nil:
		logf := t.Logf
		if logf == nil {
			logf = log.Printf
		}
		logf("decoder failed after %.1f s of audio, keeping it: %v", float64(samples)/audio.SampleRate, waitErr)
	}
	res.Duration = float64(chunker.Samples()) / audio.SampleRate
	return res, nil
}

// retryShift is how far, in seconds, the start of a suspiciously empty chunk
// moves for its one retry. The skipped audio is not transcribed.
const retryShift = 0.5

func isEmpty(c transcript.Chunk) bool {
	return len(c.Tokens) == 0 && strings.TrimSpace(c.Text) == ""
}

// exitedWithStatus reports whether err is a process that ran to its own exit
// with a non-zero status, as opposed to one killed by a signal or, on
// Windows, by a crash. A process ended by TerminateProcess on Windows looks
// like a plain exit and can't be told apart.
func exitedWithStatus(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ProcessState != nil && ee.ProcessState.Exited() && !crashStatus(ee.ExitCode())
}

// crashStatus reports whether code is a Windows NTSTATUS error such as
// 0xC0000005 (access violation), which is what a crashed process exits with
// there. Unix exit codes stop at 255. The range ends at 0xCFFFFFFF because
// ffmpeg returns small negative numbers (0xFFFFFFFE and so on) for ordinary
// errors.
func crashStatus(code int) bool { return uint32(code)>>28 == 0xC }

// transcribe runs one chunk under its own deadline and shifts the token times
// by the chunk offset.
func (t *Transcriber) transcribe(ctx context.Context, sess engine.Session, chunk audio.Chunk) (transcript.Chunk, error) {
	dur := float64(len(chunk.PCM)) / audio.SampleRate
	cctx, cancel := context.WithTimeout(ctx, t.Config.BaseTimeout+time.Duration(dur*float64(time.Second)))
	defer cancel()
	text, tokens, err := sess.Transcribe(cctx, chunk.PCM)
	if err != nil {
		if ctx.Err() != nil {
			return transcript.Chunk{}, fmt.Errorf("transcribe chunk at %.1f s: %w", chunk.Offset, ctx.Err())
		}
		return transcript.Chunk{}, fmt.Errorf("transcribe chunk at %.1f s: %w", chunk.Offset, err)
	}
	var shifted []transcript.Token
	if len(tokens) > 0 {
		shifted = make([]transcript.Token, len(tokens))
		for i, tok := range tokens {
			tok.Start += chunk.Offset
			tok.End += chunk.Offset
			shifted[i] = tok
		}
	}
	return transcript.Chunk{Offset: chunk.Offset, Duration: dur, Text: text, Tokens: shifted}, nil
}
