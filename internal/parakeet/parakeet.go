//go:build cgo

// Package parakeet binds whisper.cpp's libparakeet. It is the only package
// that uses cgo.
package parakeet

/*
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>

#include "ggml-backend.h"
#include "parakeet.h"

static int pk_verbose;
static int pk_last_level = GGML_LOG_LEVEL_NONE;

// pk_log prints library and ggml messages to stderr: everything when
// verbose, else warnings and errors. A CONT message continues the previous
// one and shares its level.
static void pk_log(enum ggml_log_level level, const char * text, void * user_data) {
	(void) user_data;
	if (level != GGML_LOG_LEVEL_CONT) {
		__atomic_store_n(&pk_last_level, (int) level, __ATOMIC_RELAXED);
	}
	int last = __atomic_load_n(&pk_last_level, __ATOMIC_RELAXED);
	if (__atomic_load_n(&pk_verbose, __ATOMIC_RELAXED) || last >= GGML_LOG_LEVEL_WARN) {
		fputs(text, stderr);
	}
}

static void pk_log_install(int verbose) {
	__atomic_store_n(&pk_verbose, verbose, __ATOMIC_RELAXED);
	parakeet_log_set(pk_log, NULL);
}

static bool pk_abort(void * data) {
	return __atomic_load_n((int *) data, __ATOMIC_RELAXED) != 0;
}

static void pk_flag_store(int * flag, int v) {
	__atomic_store_n(flag, v, __ATOMIC_RELAXED);
}

static int * pk_flag_new(void) {
	int * f = malloc(sizeof(int));
	if (f) {
		*f = 0;
	}
	return f;
}

static struct parakeet_context * pk_load(const char * path, bool use_gpu, int gpu_device) {
	struct parakeet_context_params cp = parakeet_context_default_params();
	cp.use_gpu = use_gpu;
	cp.gpu_device = gpu_device;
	return parakeet_init_from_file_with_params_no_state(path, cp);
}

static int pk_full(struct parakeet_context * ctx, struct parakeet_state * st, int n_threads,
		int * flag, const float * samples, int n_samples) {
	struct parakeet_full_params p = parakeet_full_default_params(PARAKEET_SAMPLING_GREEDY);
	p.n_threads = n_threads;
	p.abort_callback = pk_abort;
	p.abort_callback_user_data = flag;
	return parakeet_full_with_state(ctx, st, p, samples, n_samples);
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/bithyte/parakeet-server/internal/engine"
	"github.com/bithyte/parakeet-server/internal/transcript"
)

// minSamples is the shortest input passed to the library (0.1 s). Shorter
// input is zero-padded: the library's mel normalization breaks below 320
// samples and silently reuses the previous mel at 0.
const minSamples = 1600

// frameSeconds converts library token times (10 ms mel frames) to seconds.
const frameSeconds = 0.01

// Options configures model loading.
type Options struct {
	Threads   int
	UseGPU    bool
	GPUDevice int
	Verbose   bool
}

// Model is a loaded model without decoding state. Sessions hold the state.
// Close must not run while sessions are in use.
type Model struct {
	ctx     *C.struct_parakeet_context
	threads int
	verbose bool
	blank   C.parakeet_token
	unk     C.parakeet_token
	log     *log.Logger
}

var loadBackends sync.Once

// backends loads backend modules (GGML_BACKEND_DL builds, which the release
// archives use) from the executable's directory only. ggml_backend_load_all
// would also load any matching library it finds in the working directory.
func backends() {
	loadBackends.Do(func() {
		exe, err := os.Executable()
		if err == nil {
			exe, err = filepath.EvalSymlinks(exe)
		}
		if err != nil {
			log.Printf("find executable: %v; ggml backend modules not loaded", err)
			return
		}
		dir := C.CString(filepath.Dir(exe))
		defer C.free(unsafe.Pointer(dir))
		C.ggml_backend_load_all_from_path(dir)
	})
}

// Load installs the log callback, loads the ggml backends and loads the
// model at path.
func Load(path string, o Options) (*Model, error) {
	verbose := C.int(0)
	if o.Verbose {
		verbose = 1
	}
	C.pk_log_install(verbose)
	backends()

	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	ctx := C.pk_load(cpath, C.bool(o.UseGPU), C.int(o.GPUDevice))
	if ctx == nil {
		return nil, fmt.Errorf("load model %s: failed", path)
	}
	threads := o.Threads
	if threads <= 0 {
		threads = 4
	}
	return &Model{
		ctx:     ctx,
		threads: threads,
		verbose: o.Verbose,
		blank:   C.parakeet_token_blank(ctx),
		unk:     C.parakeet_token_unk(ctx),
		log:     log.New(os.Stderr, "parakeet-server: ", log.LstdFlags),
	}, nil
}

// Close frees the model. It is idempotent.
func (m *Model) Close() {
	if m.ctx != nil {
		C.parakeet_free(m.ctx)
		m.ctx = nil
	}
}

// AudioCtx is the model's native encoder window in mel frames.
func (m *Model) AudioCtx() int {
	if m.ctx == nil {
		return 0
	}
	return int(C.parakeet_model_n_audio_ctx(m.ctx))
}

// NewSession creates a decoding state.
func (m *Model) NewSession() (engine.Session, error) {
	if m.ctx == nil {
		return nil, errors.New("model is closed")
	}
	start := time.Now()
	st := C.parakeet_init_state(m.ctx)
	if st == nil {
		return nil, errors.New("create decoding state: failed")
	}
	if m.verbose {
		m.log.Printf("state created in %d ms", time.Since(start).Milliseconds())
	}
	flag := C.pk_flag_new()
	if flag == nil {
		C.parakeet_free_state(st)
		return nil, errors.New("create decoding state: out of memory")
	}
	return &session{m: m, st: st, abort: flag}, nil
}

type session struct {
	m     *Model
	st    *C.struct_parakeet_state
	abort *C.int
}

// Close frees the state. It is idempotent.
func (s *session) Close() {
	if s.st != nil {
		C.parakeet_free_state(s.st)
		s.st = nil
	}
	if s.abort != nil {
		C.free(unsafe.Pointer(s.abort))
		s.abort = nil
	}
}

func (s *session) Transcribe(ctx context.Context, pcm []float32) (string, []transcript.Token, error) {
	if s.st == nil {
		return "", nil, errors.New("session is closed")
	}
	if err := ctx.Err(); err != nil {
		return "", nil, fmt.Errorf("transcribe: %w", err)
	}
	if len(pcm) < minSamples {
		padded := make([]float32, minSamples)
		copy(padded, pcm)
		pcm = padded
	}

	done := make(chan struct{})
	watcher := make(chan struct{})
	go func() {
		defer close(watcher)
		select {
		case <-ctx.Done():
			C.pk_flag_store(s.abort, 1)
		case <-done:
		}
	}()
	rc := C.pk_full(s.m.ctx, s.st, C.int(s.m.threads), s.abort,
		(*C.float)(unsafe.Pointer(&pcm[0])), C.int(len(pcm)))
	close(done)
	<-watcher
	C.pk_flag_store(s.abort, 0)

	if err := ctx.Err(); err != nil {
		return "", nil, fmt.Errorf("transcribe: %w", err)
	}
	if rc != 0 {
		return "", nil, fmt.Errorf("transcribe: library returned %d", int(rc))
	}
	text, tokens := s.result()
	return text, tokens, nil
}

func (s *session) result() (string, []transcript.Token) {
	var text strings.Builder
	var tokens []transcript.Token
	buf := (*C.char)(C.malloc(256))
	defer C.free(unsafe.Pointer(buf))

	nseg := int(C.parakeet_full_n_segments_from_state(s.st))
	for i := 0; i < nseg; i++ {
		text.WriteString(C.GoString(C.parakeet_full_get_segment_text_from_state(s.st, C.int(i))))
		ntok := int(C.parakeet_full_n_tokens_from_state(s.st, C.int(i)))
		for j := 0; j < ntok; j++ {
			d := C.parakeet_full_get_token_data_from_state(s.st, C.int(i), C.int(j))
			if d.id == s.m.blank || d.id == s.m.unk {
				continue
			}
			str := C.parakeet_token_to_str(s.m.ctx, d.id)
			if str == nil {
				continue
			}
			C.parakeet_token_to_text(str, false, buf, 256)
			t := C.GoString(buf)
			if strings.TrimSpace(t) == "" {
				continue
			}
			tokens = append(tokens, transcript.Token{
				Text:      t,
				Start:     float64(d.t0) * frameSeconds,
				End:       float64(d.t1) * frameSeconds,
				WordStart: bool(d.is_word_start),
				LogProb:   float64(d.plog),
			})
		}
	}
	return strings.TrimSpace(text.String()), tokens
}

// Version is the library version.
func Version() string {
	return C.GoString(C.parakeet_version())
}

// SystemInfo is the library's CPU feature summary.
func SystemInfo() string {
	return strings.TrimSpace(C.GoString(C.parakeet_print_system_info()))
}

// Devices lists the ggml backend devices as "name (description)".
func Devices() []string {
	backends()
	n := int(C.ggml_backend_dev_count())
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		d := C.ggml_backend_dev_get(C.size_t(i))
		out = append(out, fmt.Sprintf("%s (%s)", C.GoString(C.ggml_backend_dev_name(d)), C.GoString(C.ggml_backend_dev_description(d))))
	}
	return out
}
