// Package integration runs the built parakeet-server binary end to end.
// Every test skips unless PARAKEET_BIN, PARAKEET_MODEL and PARAKEET_JFK are
// set and ffmpeg is on PATH; `make integration` sets them.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	binPath, modelPath, jfkPath string
	skipReason                  string

	inputDir string // generated audio, shared by all tests

	shared     *server // started on first use, killed in TestMain
	sharedOnce sync.Once
	sharedErr  error

	longOnce sync.Once
	longPath string
	longErr  error
)

// jfkPhrases must all appear in a normalized transcript of jfk.wav.
var jfkPhrases = []string{"ask not what your country can do for you", "what you can do for your country"}

func TestMain(m *testing.M) {
	binPath, modelPath, jfkPath = os.Getenv("PARAKEET_BIN"), os.Getenv("PARAKEET_MODEL"), os.Getenv("PARAKEET_JFK")
	switch {
	case binPath == "" || modelPath == "" || jfkPath == "":
		skipReason = "PARAKEET_BIN, PARAKEET_MODEL and PARAKEET_JFK must be set (run make integration)"
	default:
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			skipReason = "ffmpeg not on PATH"
		}
	}
	if skipReason == "" {
		var err error
		if inputDir, err = os.MkdirTemp("", "parakeet-integration-"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	code := m.Run()
	if shared != nil {
		shared.kill()
	}
	if inputDir != "" {
		os.RemoveAll(inputDir)
	}
	os.Exit(code)
}

func requireEnv(t *testing.T) {
	t.Helper()
	if skipReason != "" {
		t.Skip(skipReason)
	}
}

// ffmpeg runs ffmpeg with args and fails the test on error.
func ffmpeg(t *testing.T, args ...string) {
	t.Helper()
	if err := runFFmpeg(args...); err != nil {
		t.Fatal(err)
	}
}

func runFFmpeg(args ...string) error {
	cmd := exec.Command("ffmpeg", append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg %v: %v\n%s", args, err, out)
	}
	return nil
}

var inputMu sync.Mutex

// input returns the path of jfk.wav converted with the given ffmpeg output
// args, generating it on first use.
func input(t *testing.T, name string, args ...string) string {
	t.Helper()
	inputMu.Lock()
	defer inputMu.Unlock()
	p := filepath.Join(inputDir, name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	ffmpeg(t, append(append([]string{"-i", jfkPath}, args...), p)...)
	return p
}

func webmInput(t *testing.T) string { return input(t, "jfk.webm", "-c:a", "libopus") }

// longInput is jfk looped to 30 min, generated once.
func longInput(t *testing.T) string {
	t.Helper()
	longOnce.Do(func() {
		longPath = filepath.Join(inputDir, "long-30min.wav")
		longErr = runFFmpeg("-stream_loop", "-1", "-i", jfkPath, "-t", "1800", "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", longPath)
	})
	if longErr != nil {
		t.Fatal(longErr)
	}
	return longPath
}

// server is one running parakeet-server process.
type server struct {
	cmd    *exec.Cmd
	url    string
	tmpDir string
	stderr *syncBuffer
	done   chan struct{} // closed when the process exits
	err    error         // Wait result, valid after done
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Len()
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// launch starts the binary and returns once the process is running; it
// does not wait for /health.
func launch(tmpDir string, args ...string) (*server, int, error) {
	port, err := freePort()
	if err != nil {
		return nil, 0, err
	}
	all := append([]string{"--port", strconv.Itoa(port), "--tmp-dir", tmpDir}, args...)
	s := &server{
		cmd:    exec.Command(binPath, all...),
		url:    fmt.Sprintf("http://127.0.0.1:%d", port),
		tmpDir: tmpDir,
		stderr: &syncBuffer{},
		done:   make(chan struct{}),
	}
	s.cmd.Stderr = s.stderr
	prepareStop(s.cmd)
	if err := s.cmd.Start(); err != nil {
		return nil, 0, err
	}
	go func() {
		s.err = s.cmd.Wait()
		close(s.done)
	}()
	return s, port, nil
}

// waitHealthy polls /health until it answers 200, the process exits or the
// timeout passes.
func (s *server) waitHealthy(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	c := &http.Client{Timeout: time.Second}
	for time.Now().Before(deadline) {
		select {
		case <-s.done:
			return fmt.Errorf("server exited early (%v); stderr:\n%s", s.err, s.stderr)
		default:
		}
		resp, err := c.Get(s.url + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("no healthy answer in %v; stderr:\n%s", timeout, s.stderr)
}

func (s *server) kill() {
	select {
	case <-s.done:
		return
	default:
	}
	s.cmd.Process.Kill()
	<-s.done
}

// exitCode waits up to timeout for the process to exit.
func (s *server) exitCode(timeout time.Duration) (int, error) {
	select {
	case <-s.done:
	case <-time.After(timeout):
		return -1, fmt.Errorf("still running after %v", timeout)
	}
	var ee *exec.ExitError
	if s.err == nil {
		return 0, nil
	}
	if errors.As(s.err, &ee) {
		return ee.ExitCode(), nil
	}
	return -1, s.err
}

// startArgs are the flags every server gets. PARAKEET_ARGS adds more, split at
// spaces (the release workflow passes --no-gpu that way).
func startArgs() []string {
	return append([]string{"--model", modelPath}, strings.Fields(os.Getenv("PARAKEET_ARGS"))...)
}

// startServer starts a dedicated server for t, killed in t.Cleanup.
func startServer(t *testing.T) *server {
	t.Helper()
	s, _, err := launch(t.TempDir(), startArgs()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.kill)
	if err := s.waitHealthy(2 * time.Minute); err != nil {
		t.Fatal(err)
	}
	return s
}

// sharedServer is one server reused by the tests that don't stop it.
func sharedServer(t *testing.T) *server {
	t.Helper()
	sharedOnce.Do(func() {
		dir, err := os.MkdirTemp(inputDir, "tmp-")
		if err != nil {
			sharedErr = err
			return
		}
		s, _, err := launch(dir, startArgs()...)
		if err != nil {
			sharedErr = err
			return
		}
		shared = s
		sharedErr = s.waitHealthy(2 * time.Minute)
	})
	if sharedErr != nil {
		t.Fatal(sharedErr)
	}
	select {
	case <-shared.done:
		t.Fatalf("shared server exited (%v); stderr:\n%s", shared.err, shared.stderr)
	default:
	}
	return shared
}

// request builds a multipart POST of the file at path, uploaded as
// filename, with extra form fields (name, value pairs).
func request(ctx context.Context, t *testing.T, url, path, filename string, fields ...string) *http.Request {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for i := 0; i+1 < len(fields); i += 2 {
		mw.WriteField(fields[i], fields[i+1])
	}
	mw.WriteField("model", "parakeet")
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	fw.Write(data)
	mw.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/audio/transcriptions", &b)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// transcribe uploads path and returns the status and body.
func transcribe(t *testing.T, s *server, path, filename string, fields ...string) (int, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	req := request(ctx, t, s.url, path, filename, fields...)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", filename, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

type verbose struct {
	Duration float64 `json:"duration"`
	Text     string  `json:"text"`
	Segments []struct {
		Start float64 `json:"start"`
		End   float64 `json:"end"`
		Text  string  `json:"text"`
	} `json:"segments"`
	Words []struct {
		Word  string  `json:"word"`
		Start float64 `json:"start"`
		End   float64 `json:"end"`
	} `json:"words"`
}

func textOf(t *testing.T, body []byte) string {
	t.Helper()
	var v struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(body, &v); err != nil || v.Text == nil {
		t.Fatalf("bad json body %q: %v", body, err)
	}
	return *v.Text
}

var nonWord = regexp.MustCompile(`[^a-z' ]+`)

func normalize(s string) string {
	return strings.Join(strings.Fields(nonWord.ReplaceAllString(strings.ToLower(s), " ")), " ")
}

func requireJFK(t *testing.T, text string) {
	t.Helper()
	n := normalize(text)
	for _, p := range jfkPhrases {
		if !strings.Contains(n, p) {
			t.Fatalf("transcript lacks %q: %q", p, text)
		}
	}
}

func TestStartupSelfTest(t *testing.T) {
	requireEnv(t)
	s := sharedServer(t)
	if !strings.Contains(s.stderr.String(), "self-test ok") {
		t.Errorf("stderr lacks self-test ok:\n%s", s.stderr)
	}

	bad, port, err := launch(t.TempDir(), "--model", filepath.Join(t.TempDir(), "missing.bin"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bad.kill)
	code, err := bad.exitCode(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	lines := strings.Split(strings.TrimSpace(bad.stderr.String()), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "parakeet-server: ") {
		t.Errorf("want one error line on stderr, got %q", bad.stderr)
	}
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second); err == nil {
		c.Close()
		t.Errorf("something listens on port %d after a failed start", port)
	}
}

func TestFormatsOfInput(t *testing.T) {
	requireEnv(t)
	s := sharedServer(t)
	cases := []struct{ name, path string }{
		{"jfk.wav", jfkPath},
		{"jfk.webm", webmInput(t)},
		{"jfk.m4a", input(t, "jfk.m4a", "-c:a", "aac")},
		{"jfk.mp3", input(t, "jfk.mp3", "-c:a", "libmp3lame")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, body := transcribe(t, s, c.path, c.name)
			if status != http.StatusOK {
				t.Fatalf("status %d: %s", status, body)
			}
			requireJFK(t, textOf(t, body))
		})
	}
}

var chunksRe = regexp.MustCompile(`(\d+) chunk\(s\)`)

func TestLongFileChunks(t *testing.T) {
	requireEnv(t)
	s := sharedServer(t)
	p := filepath.Join(t.TempDir(), "long-300s.wav")
	ffmpeg(t, "-stream_loop", "-1", "-i", jfkPath, "-t", "300", "-c:a", "pcm_s16le", p)

	before := s.stderr.Len()
	status, body := transcribe(t, s, p, "long.wav", "response_format", "verbose_json")
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	var v verbose
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	if v.Duration < 299 || v.Duration > 301 {
		t.Errorf("duration %.2f, want about 300", v.Duration)
	}
	if len(v.Segments) == 0 {
		t.Fatal("no segments")
	}
	for i, seg := range v.Segments {
		if seg.End > v.Duration+1e-6 {
			t.Errorf("segment %d ends at %.3f, after duration %.3f", i, seg.End, v.Duration)
		}
		if seg.Start > seg.End {
			t.Errorf("segment %d starts at %.3f after its end %.3f", i, seg.Start, seg.End)
		}
		if i > 0 && seg.Start < v.Segments[i-1].Start {
			t.Errorf("segment %d starts at %.3f, before segment %d at %.3f", i, seg.Start, i-1, v.Segments[i-1].Start)
		}
	}
	log := s.stderr.String()[before:]
	m := chunksRe.FindStringSubmatch(log)
	if m == nil {
		t.Fatalf("no chunk count in stderr:\n%s", log)
	}
	if n, _ := strconv.Atoi(m[1]); n < 3 {
		t.Errorf("%d chunk(s), want >= 3", n)
	}
}

func TestWordTimes(t *testing.T) {
	requireEnv(t)
	s := sharedServer(t)
	status, body := transcribe(t, s, jfkPath, "jfk.wav",
		"response_format", "verbose_json", "timestamp_granularities[]", "word")
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	var v verbose
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	for _, w := range v.Words {
		if strings.HasPrefix(strings.ToLower(w.Word), "americans") {
			if w.Start < 1.5 || w.Start > 4 {
				t.Errorf("%q starts at %.3f, want in [1.5, 4]", w.Word, w.Start)
			}
			return
		}
	}
	t.Fatalf("no word Americans in %s", body)
}

func TestTinyInput(t *testing.T) {
	requireEnv(t)
	s := sharedServer(t)
	p := input(t, "tiny.wav", "-ar", "16000", "-ac", "1", "-af", "atrim=end_sample=100", "-c:a", "pcm_s16le")
	status, body := transcribe(t, s, p, "tiny.wav")
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	if text := textOf(t, body); text != "" {
		t.Errorf("text %q, want empty", text)
	}
}

func TestNoTextInLogs(t *testing.T) {
	requireEnv(t)
	s := sharedServer(t)
	status, body := transcribe(t, s, jfkPath, "private-name.wav")
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	requireJFK(t, textOf(t, body))
	log := strings.ToLower(s.stderr.String())
	if strings.Contains(log, "americans") || strings.Contains(log, "private-name") {
		t.Errorf("stderr leaks transcript or filename:\n%s", s.stderr)
	}
}

func TestAbortThenServe(t *testing.T) {
	requireEnv(t)
	s := sharedServer(t)
	long := longInput(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req := request(ctx, t, s.url, long, "long.wav")
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("30 min file answered %d within 2 s", resp.StatusCode)
	}

	start := time.Now()
	status, body := transcribe(t, s, jfkPath, "jfk.wav")
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	requireJFK(t, textOf(t, body))
	if d := time.Since(start); d > 60*time.Second {
		t.Errorf("next request took %v, want <= 60 s", d)
	}
}

// The two SIGTERM tests send Ctrl+Break on Windows, see askToStop.

func TestSIGTERMIdle(t *testing.T) {
	requireEnv(t)
	s := startServer(t)
	if err := askToStop(s.cmd); err != nil {
		t.Fatal(err)
	}
	code, err := s.exitCode(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("exit code %d, want 0; stderr:\n%s", code, s.stderr)
	}
}

func TestSIGTERMBusy(t *testing.T) {
	requireEnv(t)
	long := longInput(t)
	s := startServer(t)

	// The client's answer is not checked: the 503 can lose to the
	// connection close.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req := request(ctx, t, s.url, long, "long.wav")
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	waitStored(t, s, long)

	if err := askToStop(s.cmd); err != nil {
		t.Fatal(err)
	}
	code, err := s.exitCode(15 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("exit code %d, want 0; stderr:\n%s", code, s.stderr)
	}
	entries, err := os.ReadDir(s.tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("--tmp-dir not empty after exit: %v", names)
	}
}

// waitStored polls until the server has stored the whole upload of path
// under its --tmp-dir, so the request is past the upload and transcribing.
func waitStored(t *testing.T, s *server, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	pattern := filepath.Join(s.tmpDir, "parakeet-*", "input"+filepath.Ext(path))
	start := time.Now()
	for {
		stored, _ := filepath.Glob(pattern)
		for _, p := range stored {
			if st, err := os.Stat(p); err == nil && st.Size() == fi.Size() {
				return
			}
		}
		select {
		case <-s.done:
			t.Fatalf("server exited during the upload (%v); stderr:\n%s", s.err, s.stderr)
		default:
		}
		switch waited := time.Since(start); {
		case len(stored) == 0 && waited > 10*time.Second:
			t.Fatalf("no %s appeared within 10 s; stderr:\n%s", pattern, s.stderr)
		case waited > time.Minute:
			t.Fatalf("upload not fully stored within 1 min; stderr:\n%s", s.stderr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestTruncatedUpload(t *testing.T) {
	requireEnv(t)
	s := sharedServer(t)
	data, err := os.ReadFile(webmInput(t))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "half.webm")
	if err := os.WriteFile(p, data[:len(data)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	status, body := transcribe(t, s, p, "half.webm")
	t.Logf("truncated webm: %d %s", status, body)
	switch status {
	case http.StatusOK:
		text := normalize(textOf(t, body))
		full := "and so my fellow americans ask not what your country can do for you ask what you can do for your country"
		if text == "" {
			t.Error("200 with empty text")
		}
		// The last word may be cut mid-word, so it is not compared.
		words, want := strings.Fields(text), strings.Fields(full)
		if len(words) > len(want) {
			t.Fatalf("text %q is longer than the JFK sentence", text)
		}
		for i := 0; i+1 < len(words); i++ {
			if words[i] != want[i] {
				t.Fatalf("text %q is not a prefix of the JFK sentence (word %d is %q, want %q)", text, i, words[i], want[i])
			}
		}
	case http.StatusBadRequest:
	default:
		t.Errorf("status %d, want 200 or 400: %s", status, body)
	}
	if err := s.waitHealthy(10 * time.Second); err != nil {
		t.Fatal(err)
	}
}
