// Package server is the HTTP front end: the OpenAI-style transcription
// endpoint, health checks, request limits and the one-at-a-time gate.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/bithyte/parakeet-server/internal/pipeline"
	"github.com/bithyte/parakeet-server/internal/transcript"
)

const route = "/v1/audio/transcriptions"

// Runner transcribes the audio file at path. *pipeline.Transcriber is one.
type Runner interface {
	Run(ctx context.Context, path string) (pipeline.Result, error)
}

// Config holds the server limits.
type Config struct {
	MaxUploadBytes int64  // limit on the whole request body
	TmpDir         string // parent of the per-request temp dirs; "" means the system default
	MaxQueue       int    // requests allowed to wait behind the running one
}

// Server serves the API. Create it with New.
type Server struct {
	cfg    Config
	runner Runner
	gate   *gate
	log    *log.Logger

	root       context.Context // cancelled by Shutdown
	cancelRoot context.CancelFunc

	mu       sync.Mutex
	dirs     map[string]struct{} // temp dirs of requests in flight
	shutdown bool                // set by Shutdown; track refuses new dirs

	// hook, when set (tests only), is called with "entered", "waiting" and
	// "done" at the matching points of a transcription request.
	hook func(event string)
}

// New returns a Server that hands uploads to r.
func New(cfg Config, r Runner) *Server {
	root, cancel := context.WithCancel(context.Background())
	return &Server{
		cfg:        cfg,
		runner:     r,
		gate:       newGate(cfg.MaxQueue),
		log:        log.New(os.Stderr, "parakeet-server: ", log.LstdFlags),
		root:       root,
		cancelRoot: cancel,
		dirs:       map[string]struct{}{},
	}
}

// Handler returns the http.Handler for all routes.
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serve) }

// Shutdown cancels every in-flight request, waits up to wait for the running
// transcription to return, and removes the temp dirs still registered. It
// reports whether the runner returned in time. Call it once.
func (s *Server) Shutdown(wait time.Duration) (idle bool) {
	s.cancelRoot()
	idle = s.gate.Close(wait)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shutdown = true
	for d := range s.dirs {
		os.RemoveAll(d)
		delete(s.dirs, d)
	}
	return idle
}

func (s *Server) emit(event string) {
	if s.hook != nil {
		s.hook(event)
	}
}

// track registers dir for removal by Shutdown. It reports false, and does
// not register dir, once Shutdown has cleaned up; the caller removes dir.
func (s *Server) track(dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdown {
		return false
	}
	s.dirs[dir] = struct{}{}
	return true
}

func (s *Server) untrack(dir string) {
	s.mu.Lock()
	delete(s.dirs, dir)
	s.mu.Unlock()
	os.RemoveAll(dir)
}

// reply is a response to write. A nil *reply means the client is gone.
type reply struct {
	status      int
	contentType string
	body        []byte
	retryAfter  string
	closeConn   bool
}

func jsonReply(status int, v any) *reply {
	b, _ := json.Marshal(v)
	return &reply{status: status, contentType: "application/json; charset=utf-8", body: b}
}

func errReply(status int, msg string) *reply {
	typ := "invalid_request_error"
	if status >= 500 {
		typ = "server_error"
	}
	type errBody struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	}
	return jsonReply(status, struct {
		Error errBody `json:"error"`
	}{errBody{msg, typ}})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	var rep *reply
	switch {
	case r.Method == http.MethodGet && (r.URL.Path == "/health" || r.URL.Path == route+"/health"):
		rep = jsonReply(http.StatusOK, map[string]string{"status": "ok"})
	case r.Method == http.MethodPost && r.URL.Path == route:
		rep = s.transcribe(w, r)
		s.emit("done")
	default:
		rep = errReply(http.StatusNotFound, "not found")
	}
	if rep == nil {
		return
	}
	h := w.Header()
	h.Set("Content-Type", rep.contentType)
	h.Set("Content-Length", strconv.Itoa(len(rep.body)))
	if rep.retryAfter != "" {
		h.Set("Retry-After", rep.retryAfter)
	}
	if rep.closeConn {
		h.Set("Connection", "close")
	}
	w.WriteHeader(rep.status)
	w.Write(rep.body)
}

// transcribe handles one POST to the transcription route. The temp dir and
// the gate place are released before it returns, so before the response is
// written.
func (s *Server) transcribe(w http.ResponseWriter, r *http.Request) *reply {
	max := s.cfg.MaxUploadBytes
	if s.root.Err() != nil {
		return early(errReply(http.StatusServiceUnavailable, "server is shutting down"))
	}
	if !isMultipart(r.Header.Get("Content-Type")) {
		return early(errReply(http.StatusBadRequest, "expected multipart/form-data with a boundary"))
	}
	if r.Header.Get("Content-Length") == "" && len(r.TransferEncoding) == 0 {
		return early(errReply(http.StatusLengthRequired, "Content-Length or chunked encoding required"))
	}
	if r.ContentLength == 0 || r.ContentLength > max {
		return early(errReply(http.StatusRequestEntityTooLarge, tooLargeMsg(max)))
	}

	// Take a place before reading the body: this is the 503 check, and it
	// bounds the uploads on disk to MaxQueue+1.
	t, err := s.gate.Enter()
	if err != nil {
		rep := early(errReply(http.StatusServiceUnavailable, "too many requests waiting, retry later"))
		rep.retryAfter = "5"
		return rep
	}
	defer t.Release()
	s.emit("entered")

	// ctx ends when the client leaves or Shutdown runs.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.root, cancel)()

	dir, err := os.MkdirTemp(s.cfg.TmpDir, "parakeet-")
	if err != nil {
		s.log.Printf("create temp dir: %v", err)
		return errReply(http.StatusInternalServerError, "transcription failed")
	}
	if !s.track(dir) {
		os.RemoveAll(dir)
		return s.canceled(r)
	}
	defer s.untrack(dir)

	body := &countReader{r: http.MaxBytesReader(w, r.Body, max)}
	up, uerr := readUpload(body, r.Header.Get("Content-Type"), dir, max)
	if uerr != nil {
		if uerr.status == http.StatusBadRequest && body.n == 0 && (uerr.cause == nil || errors.Is(uerr.cause, io.EOF)) {
			// An empty chunked body: the same 413 as Content-Length 0.
			uerr = &uploadError{status: http.StatusRequestEntityTooLarge, msg: tooLargeMsg(max)}
		}
		s.log.Printf("upload rejected (%d): %v", uerr.status, uerr)
		rep := errReply(uerr.status, uerr.msg)
		rep.closeConn = true
		return rep
	}

	format := up.first("response_format")
	if format == "" {
		format = "json"
	}
	if !transcript.ValidFormat(format) {
		return errReply(http.StatusBadRequest, "response_format must be one of json, text, verbose_json, srt, vtt")
	}
	opts := transcript.Options{Format: format, Language: up.first("language")}
	for _, g := range up.fields["timestamp_granularities[]"] {
		if g == "word" {
			opts.Words = true
		}
	}

	s.emit("waiting")
	if err := t.Wait(ctx); err != nil {
		s.log.Printf("gave up waiting: %v", err)
		return s.canceled(r)
	}
	// Shutdown cancels ctx asynchronously, so a waiter can win the slot
	// after it started; check the root directly before running.
	if s.root.Err() != nil {
		t.Release()
		return s.canceled(r)
	}

	start := time.Now()
	res, err := s.runner.Run(ctx, up.path)
	wall := time.Since(start)
	if err != nil {
		if ctx.Err() != nil {
			s.log.Printf("canceled after %.1f s: %v", wall.Seconds(), err)
			return s.canceled(r)
		}
		var in *pipeline.InputError
		if errors.As(err, &in) {
			s.log.Printf("bad input: %v", err)
			return errReply(http.StatusBadRequest, in.Msg)
		}
		s.log.Printf("failed: %v", err)
		return errReply(http.StatusInternalServerError, "transcription failed")
	}

	opts.Duration = res.Duration
	out, ctype, err := transcript.Render(res.Chunks, opts)
	if err != nil {
		s.log.Printf("render: %v", err)
		return errReply(http.StatusInternalServerError, "transcription failed")
	}
	words := 0
	for _, seg := range transcript.Segments(res.Chunks) {
		words += len(seg.Words)
	}
	s.log.Printf("%d bytes, %.1f s audio, %d chunk(s), %d empty, %.1f s, %d words",
		up.size, res.Duration, len(res.Chunks), res.EmptyChunks, wall.Seconds(), words)
	return &reply{status: http.StatusOK, contentType: ctype, body: out}
}

// early marks a rejection sent without reading the body: the connection is
// closed after it.
func early(rep *reply) *reply {
	rep.closeConn = true
	return rep
}

// canceled answers a request whose context ended: nothing if the client left,
// 503 if the server is shutting down.
func (s *Server) canceled(r *http.Request) *reply {
	if r.Context().Err() != nil {
		return nil
	}
	return errReply(http.StatusServiceUnavailable, "server is shutting down")
}

// countReader counts the bytes read through it.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
