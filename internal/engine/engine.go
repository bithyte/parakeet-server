// Package engine defines the speech-to-text engine the pipeline drives.
package engine

import (
	"context"

	"github.com/bithyte/parakeet-server/internal/transcript"
)

// Engine hands out sessions. A session holds the per-request decoding state;
// the model itself is shared.
type Engine interface {
	NewSession() (Session, error)
}

// Session transcribes consecutive chunks of one request. It is used by one
// goroutine at a time.
type Session interface {
	// Transcribe returns the text and tokens for 16 kHz mono pcm. Token times
	// are in seconds relative to pcm[0]. When ctx ends first it returns an
	// error wrapping ctx.Err().
	Transcribe(ctx context.Context, pcm []float32) (text string, tokens []transcript.Token, err error)
	Close()
}
