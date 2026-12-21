package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"parakeet-server/internal/pipeline"
	"parakeet-server/internal/transcript"
)

// sample is the transcript the fake runner returns by default.
func sample() pipeline.Result {
	return pipeline.Result{
		Duration: 4,
		Chunks: []transcript.Chunk{{
			Offset: 0, Duration: 4, Text: " Salut lume.",
			Tokens: []transcript.Token{
				{Text: " Salut", Start: 0, End: 1, WordStart: true, LogProb: -0.1},
				{Text: " lume", Start: 1, End: 2, WordStart: true, LogProb: -0.2},
				{Text: ".", Start: 2, End: 2, LogProb: -0.1},
			},
		}},
	}
}

// call is what the fake runner saw.
type call struct {
	suffix string
	data   []byte
	dir    string
}

// fakeRunner records uploads and runs a script. started gets a value when a
// Run begins; script, when set, replaces the default answer.
type fakeRunner struct {
	mu      sync.Mutex
	calls   []call
	started chan struct{}
	script  func(ctx context.Context, path string) (pipeline.Result, error)
}

func newFakeRunner() *fakeRunner { return &fakeRunner{started: make(chan struct{}, 100)} }

func (f *fakeRunner) Run(ctx context.Context, path string) (pipeline.Result, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return pipeline.Result{}, err
	}
	f.mu.Lock()
	f.calls = append(f.calls, call{filepath.Ext(path), data, filepath.Dir(path)})
	f.mu.Unlock()
	f.started <- struct{}{}
	if f.script != nil {
		return f.script(ctx, path)
	}
	return sample(), nil
}

func (f *fakeRunner) last(t *testing.T) call {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("runner was never called")
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// syncBuf is a log sink safe for concurrent use.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type env struct {
	srv    *Server
	ts     *httptest.Server
	tmp    string
	logs   *syncBuf
	runner *fakeRunner
	events chan string
}

// newEnv starts a server over a fake runner. Events from the server hook are
// delivered on env.events (buffered, so the server never blocks on them).
func newEnv(t *testing.T, cfg Config) *env {
	t.Helper()
	e := &env{tmp: t.TempDir(), logs: &syncBuf{}, runner: newFakeRunner(), events: make(chan string, 1000)}
	cfg.TmpDir = e.tmp
	if cfg.MaxUploadBytes == 0 {
		cfg.MaxUploadBytes = 1 << 20
	}
	e.srv = New(cfg, e.runner)
	e.srv.log = log.New(e.logs, "parakeet-server: ", 0)
	e.srv.hook = func(ev string) { e.events <- ev }
	e.ts = httptest.NewServer(e.srv.Handler())
	t.Cleanup(e.ts.Close)
	return e
}

// wait blocks until the hook delivers ev, skipping other events.
func (e *env) wait(t *testing.T, ev string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case got := <-e.events:
			if got == ev {
				return
			}
		case <-timeout:
			t.Fatalf("timed out waiting for event %q", ev)
		}
	}
}

func (e *env) tmpEntries(t *testing.T) []string {
	t.Helper()
	ents, err := os.ReadDir(e.tmp)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, en := range ents {
		names = append(names, en.Name())
	}
	return names
}

func (e *env) url() string  { return e.ts.URL + route }
func (e *env) addr() string { return e.ts.Listener.Addr().String() }

type part struct {
	name, filename string
	data           []byte
}

func field(name, value string) part { return part{name: name, data: []byte(value)} }
func filePart(filename string, data []byte) part {
	return part{name: "file", filename: filename, data: data}
}

// multipartBody builds a body with the parts in the given order.
func multipartBody(t testing.TB, parts ...part) (contentType string, body []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range parts {
		var dst io.Writer
		var err error
		if p.filename != "" {
			dst, err = w.CreateFormFile(p.name, p.filename)
		} else {
			dst, err = w.CreateFormField(p.name)
		}
		if err != nil {
			t.Fatal(err)
		}
		dst.Write(p.data)
	}
	w.Close()
	return w.FormDataContentType(), buf.Bytes()
}

func post(t *testing.T, url, ctype string, body []byte) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return do(t, req)
}

func do(t *testing.T, req *http.Request) (int, http.Header, string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(b)
}

// postParts posts a normal multipart request.
func postParts(t *testing.T, e *env, parts ...part) (int, http.Header, string) {
	t.Helper()
	ctype, body := multipartBody(t, parts...)
	return post(t, e.url(), ctype, body)
}

// rawRequest sends raw bytes and reads one response. It closes the write side
// afterwards only when closeWrite is set.
func rawRequest(t *testing.T, addr, req string) (int, http.Header, string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// chunkedRequest renders a raw chunked POST with the body cut into pieces of
// step bytes.
func chunkedRequest(ctype string, body []byte, step int) string {
	var sb strings.Builder
	sb.WriteString("POST " + route + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\n")
	sb.WriteString("Content-Type: " + ctype + "\r\nTransfer-Encoding: chunked\r\n\r\n")
	for i := 0; i < len(body); i += step {
		end := min(i+step, len(body))
		fmt.Fprintf(&sb, "%x", end-i)
		sb.WriteString("\r\n")
		sb.Write(body[i:end])
		sb.WriteString("\r\n")
	}
	sb.WriteString("0\r\n\r\n")
	return sb.String()
}

// errMessage decodes the error body and checks its shape.
func errMessage(t *testing.T, body, wantType string) string {
	t.Helper()
	var v struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("error body %q is not JSON: %v", body, err)
	}
	if v.Error.Type != wantType || v.Error.Message == "" {
		t.Fatalf("error body %q: want type %q and a message", body, wantType)
	}
	return v.Error.Message
}
