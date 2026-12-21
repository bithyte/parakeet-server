//go:build !cgo

// Package parakeet binds whisper.cpp's libparakeet. Built without cgo, Load
// always fails; the rest of the module still builds and tests.
package parakeet

import (
	"errors"

	"github.com/bithyte/parakeet-server/internal/engine"
)

// Options configures model loading.
type Options struct {
	Threads   int
	UseGPU    bool
	GPUDevice int
	Verbose   bool
}

// Model is never created without cgo.
type Model struct{}

// Load always fails without cgo.
func Load(path string, o Options) (*Model, error) {
	return nil, errors.New("parakeet-server was built without cgo")
}

// NewSession always fails without cgo.
func (m *Model) NewSession() (engine.Session, error) {
	return nil, errors.New("parakeet-server was built without cgo")
}

// Close does nothing without cgo.
func (m *Model) Close() {}

// AudioCtx is 0 without cgo.
func (m *Model) AudioCtx() int { return 0 }

// Version is empty without cgo.
func Version() string { return "" }

// SystemInfo is empty without cgo.
func SystemInfo() string { return "" }

// Devices is empty without cgo.
func Devices() []string { return nil }
