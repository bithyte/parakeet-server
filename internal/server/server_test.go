package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bithyte/parakeet-server/internal/pipeline"
	"github.com/bithyte/parakeet-server/internal/transcript"
)

func TestHealth(t *testing.T) {
	e := newEnv(t, Config{})
	for _, p := range []string{"/health", route + "/health"} {
		resp, err := http.Get(e.ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]string
		json.NewDecoder(resp.Body).Decode(&v)
		resp.Body.Close()
		if resp.StatusCode != 200 || v["status"] != "ok" {
			t.Fatalf("GET %s: %d %v", p, resp.StatusCode, v)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Fatalf("GET %s Content-Type %q", p, ct)
		}
	}
}

func TestHealthDuringTranscription(t *testing.T) {
	e := newEnv(t, Config{})
	release := make(chan struct{})
	e.runner.script = func(ctx context.Context, _ string) (pipeline.Result, error) {
		<-release
		return sample(), nil
	}
	done := make(chan int, 1)
	go func() {
		code, _, _ := postParts(t, e, filePart("a.wav", []byte("x")))
		done <- code
	}()
	<-e.runner.started
	c := http.Client{Timeout: time.Second}
	resp, err := c.Get(e.ts.URL + "/health")
	if err != nil {
		t.Fatalf("health while a transcription runs: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("health: %d", resp.StatusCode)
	}
	close(release)
	if code := <-done; code != 200 {
		t.Fatalf("transcription: %d", code)
	}
}

func TestNotFound(t *testing.T) {
	e := newEnv(t, Config{})
	for _, c := range []struct{ method, path string }{
		{"GET", "/x"}, {"POST", "/x"}, {"GET", route}, {"POST", "/health"}, {"POST", route + "/health"},
	} {
		req, _ := http.NewRequest(c.method, e.ts.URL+c.path, strings.NewReader("x"))
		code, hdr, body := do(t, req)
		if code != 404 {
			t.Errorf("%s %s: %d, want 404", c.method, c.path, code)
			continue
		}
		if ct := hdr.Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Errorf("%s %s Content-Type %q", c.method, c.path, ct)
		}
		errMessage(t, body, "invalid_request_error")
	}
}

func TestJSONAnswerAndSuffix(t *testing.T) {
	e := newEnv(t, Config{})
	payload := []byte("RIFF\r\n\x00\x00audio\r\n--not-a-boundary\r\n\x00")
	code, hdr, body := postParts(t, e, field("model", "parakeet"), filePart("a.webm", payload))
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if ct := hdr.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type %q", ct)
	}
	if body != `{"text":"Salut lume."}` {
		t.Fatalf("body %q", body)
	}
	c := e.runner.last(t)
	if c.suffix != ".webm" || string(c.data) != string(payload) {
		t.Fatalf("runner saw suffix %q data %q", c.suffix, c.data)
	}
}

func TestFieldsAnyOrder(t *testing.T) {
	e := newEnv(t, Config{})
	data := []byte("audio")
	_, _, before := postParts(t, e, field("response_format", "verbose_json"), field("language", "ro"), filePart("a.wav", data))
	_, _, after := postParts(t, e, filePart("a.wav", data), field("response_format", "verbose_json"), field("language", "ro"))
	if before != after || !strings.Contains(before, `"language":"ro"`) {
		t.Fatalf("before:\n%s\nafter:\n%s", before, after)
	}
}

func TestFormats(t *testing.T) {
	e := newEnv(t, Config{})
	chunks := sample().Chunks
	render := func(o transcript.Options) string {
		o.Duration = 4
		b, _, err := transcript.Render(chunks, o)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	cases := []struct {
		name   string
		parts  []part
		want   string
		ctype  string
		verify func(t *testing.T, body string)
	}{
		{name: "default", want: `{"text":"Salut lume."}`, ctype: "application/json; charset=utf-8"},
		{name: "json", parts: []part{field("response_format", "json")}, want: `{"text":"Salut lume."}`, ctype: "application/json; charset=utf-8"},
		{name: "text", parts: []part{field("response_format", "text")}, want: "Salut lume.\n", ctype: "text/plain; charset=utf-8"},
		{name: "verbose_json", parts: []part{field("response_format", "verbose_json")},
			want: render(transcript.Options{Format: "verbose_json"}), ctype: "application/json; charset=utf-8",
			verify: func(t *testing.T, body string) {
				if strings.Contains(body, `"words"`) {
					t.Error("words present without timestamp_granularities[]=word")
				}
			}},
		{name: "verbose_json words twice", parts: []part{field("response_format", "verbose_json"),
			field("timestamp_granularities[]", "word"), field("timestamp_granularities[]", "word")},
			want: render(transcript.Options{Format: "verbose_json", Words: true}), ctype: "application/json; charset=utf-8",
			verify: func(t *testing.T, body string) {
				var v struct{ Words []struct{ Word string } }
				if err := json.Unmarshal([]byte(body), &v); err != nil {
					t.Fatal(err)
				}
				if len(v.Words) != 2 {
					t.Errorf("want 2 words (no duplicates), got %+v", v.Words)
				}
			}},
		{name: "segment granularity only", parts: []part{field("response_format", "verbose_json"),
			field("timestamp_granularities[]", "segment")},
			want: render(transcript.Options{Format: "verbose_json"}), ctype: "application/json; charset=utf-8"},
		{name: "srt", parts: []part{field("response_format", "srt")},
			want: render(transcript.Options{Format: "srt"}), ctype: "text/plain; charset=utf-8"},
		{name: "vtt", parts: []part{field("response_format", "vtt")},
			want: render(transcript.Options{Format: "vtt"}), ctype: "text/vtt; charset=utf-8",
			verify: func(t *testing.T, body string) {
				if !strings.HasPrefix(body, "WEBVTT\n\n") {
					t.Errorf("vtt body %q", body)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			parts := append(append([]part{}, c.parts...), filePart("a.wav", []byte("x")))
			code, hdr, body := postParts(t, e, parts...)
			if code != 200 {
				t.Fatalf("%d %s", code, body)
			}
			if body != c.want {
				t.Errorf("body\n%q\nwant\n%q", body, c.want)
			}
			if got := hdr.Get("Content-Type"); got != c.ctype {
				t.Errorf("Content-Type %q, want %q", got, c.ctype)
			}
			if c.verify != nil {
				c.verify(t, body)
			}
		})
	}
}

func TestLanguageEchoedInVerboseJSON(t *testing.T) {
	e := newEnv(t, Config{})
	for lang, want := range map[string]string{"ro": "ro", " de ": "de", "": "unknown"} {
		_, _, body := postParts(t, e, field("response_format", "verbose_json"), field("language", lang), filePart("a.wav", []byte("x")))
		var v struct{ Language string }
		if err := json.Unmarshal([]byte(body), &v); err != nil || v.Language != want {
			t.Errorf("language %q: got %q (%v), want %q", lang, v.Language, err, want)
		}
	}
}

func TestBadFormatBeforeRun(t *testing.T) {
	e := newEnv(t, Config{})
	code, _, body := postParts(t, e, field("response_format", "xml"), filePart("a.wav", []byte("x")))
	if code != 400 {
		t.Fatalf("%d %s", code, body)
	}
	if msg := errMessage(t, body, "invalid_request_error"); !strings.Contains(msg, "response_format") {
		t.Fatalf("message %q", msg)
	}
	if n := e.runner.count(); n != 0 {
		t.Fatalf("runner called %d times", n)
	}
}

func TestWeirdSuffixDropped(t *testing.T) {
	e := newEnv(t, Config{})
	for _, c := range []struct{ filename, want string }{
		{"../../x.we;bm", ""},
		{"a.toolongextension", ""},
		{"x.we$bm", ""},
		{"noext", ""},
		{"a.", ""},
		{"../x.webm", ".webm"},
		{"a.b.M4A", ".M4A"},
		{"a.123456789", ".123456789"},
		{"a.1234567890", ""},
	} {
		if code, _, body := postParts(t, e, filePart(c.filename, []byte("x"))); code != 200 {
			t.Fatalf("%q: %d %s", c.filename, code, body)
		}
		if got := e.runner.last(t).suffix; got != c.want {
			t.Errorf("filename %q: suffix %q, want %q", c.filename, got, c.want)
		}
	}
}

func TestErrors(t *testing.T) {
	e := newEnv(t, Config{MaxUploadBytes: 100000})
	okCtype, okBody := multipartBody(t, filePart("a.wav", []byte("x")))

	t.Run("not multipart", func(t *testing.T) {
		code, _, body := post(t, e.url(), "application/json", []byte("x"))
		if code != 400 {
			t.Fatalf("%d %s", code, body)
		}
		errMessage(t, body, "invalid_request_error")
	})
	t.Run("no content type", func(t *testing.T) {
		if code, _, _ := post(t, e.url(), "", []byte("x")); code != 400 {
			t.Fatal(code)
		}
	})
	t.Run("no boundary", func(t *testing.T) {
		if code, _, _ := post(t, e.url(), "multipart/form-data", okBody); code != 400 {
			t.Fatal(code)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		code, _, body := postParts(t, e, field("model", "m"))
		if code != 400 || !strings.Contains(body, "file") {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("empty file", func(t *testing.T) {
		if code, _, body := postParts(t, e, filePart("a.wav", nil)); code != 400 {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("garbage multipart body", func(t *testing.T) {
		if code, _, body := post(t, e.url(), okCtype, []byte("this is not multipart")); code != 400 {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("no Content-Length and not chunked", func(t *testing.T) {
		req := "POST " + route + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Type: " + okCtype + "\r\n\r\n"
		code, _, body := rawRequest(t, e.addr(), req)
		if code != 411 {
			t.Fatalf("%d %s", code, body)
		}
		errMessage(t, body, "invalid_request_error")
	})
	t.Run("Content-Length 0", func(t *testing.T) {
		req := "POST " + route + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: 0\r\nContent-Type: " + okCtype + "\r\n\r\n"
		code, _, body := rawRequest(t, e.addr(), req)
		if code != 413 {
			t.Fatalf("%d %s", code, body)
		}
		errMessage(t, body, "invalid_request_error")
	})
	t.Run("field over 4 KB", func(t *testing.T) {
		code, _, body := postParts(t, e, field("prompt", strings.Repeat("a", 4097)), filePart("a.wav", []byte("x")))
		if code != 400 {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("field of 4 KB is fine", func(t *testing.T) {
		code, _, body := postParts(t, e, field("prompt", strings.Repeat("a", 4096)), filePart("a.wav", []byte("x")))
		if code != 200 {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("unknown field over 4 KB", func(t *testing.T) {
		code, _, _ := postParts(t, e, field("whatever", strings.Repeat("a", 5000)), filePart("a.wav", []byte("x")))
		if code != 400 {
			t.Fatal(code)
		}
	})
	t.Run("empty chunked body", func(t *testing.T) {
		req := "POST " + route + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\nTransfer-Encoding: chunked\r\nContent-Type: " +
			okCtype + "\r\n\r\n0\r\n\r\n"
		code, _, body := rawRequest(t, e.addr(), req)
		if code != 413 {
			t.Fatalf("%d %s", code, body)
		}
		errMessage(t, body, "invalid_request_error")
	})
	t.Run("malformed chunked", func(t *testing.T) {
		req := "POST " + route + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\nTransfer-Encoding: chunked\r\nContent-Type: " +
			okCtype + "\r\n\r\nZZZ\r\nabc\r\n0\r\n\r\n"
		if code, _, body := rawRequest(t, e.addr(), req); code != 400 {
			t.Fatalf("%d %s", code, body)
		}
	})
}

func TestFieldsAreBounded(t *testing.T) {
	e := newEnv(t, Config{})
	// Unknown fields are read and dropped: any number of them is fine.
	parts := []part{field("response_format", "text")}
	for i := 0; i < 500; i++ {
		parts = append(parts, field(fmt.Sprintf("junk%d", i), "x"))
	}
	parts = append(parts, filePart("a.wav", []byte("x")))
	if code, _, body := postParts(t, e, parts...); code != 200 || body != "Salut lume.\n" {
		t.Fatalf("%d %q", code, body)
	}
	// Only the fields the server uses are stored.
	ctype, body := multipartBody(t, parts...)
	up, uerr := readUpload(bytes.NewReader(body), ctype, t.TempDir(), 1<<20)
	if uerr != nil {
		t.Fatal(uerr)
	}
	if len(up.fields) != 1 || up.first("response_format") != "text" {
		t.Fatalf("stored fields: %v", up.fields)
	}
	// A kept field may repeat up to the cap, not beyond.
	rep := func(n int) int {
		parts := []part{filePart("a.wav", []byte("x"))}
		for i := 0; i < n; i++ {
			parts = append(parts, field("timestamp_granularities[]", "word"))
		}
		code, _, _ := postParts(t, e, parts...)
		return code
	}
	if code := rep(maxFieldValues); code != 200 {
		t.Fatalf("%d values: %d", maxFieldValues, code)
	}
	if code := rep(maxFieldValues + 1); code != 400 {
		t.Fatalf("%d values: %d", maxFieldValues+1, code)
	}
}

func TestChunkedUpload(t *testing.T) {
	e := newEnv(t, Config{})
	payload := []byte(strings.Repeat("chunked-audio\r\n", 10))
	ctype, body := multipartBody(t, field("response_format", "text"), filePart("a.wav", payload))
	code, _, out := rawRequest(t, e.addr(), chunkedRequest(ctype, body, 7))
	if code != 200 || out != "Salut lume.\n" {
		t.Fatalf("%d %q", code, out)
	}
	if got := e.runner.last(t).data; string(got) != string(payload) {
		t.Fatalf("runner saw %q", got)
	}
}

// bodyOfLen builds a multipart body of exactly n bytes by padding the file.
func bodyOfLen(t *testing.T, n int) (string, []byte) {
	t.Helper()
	ctype, base := multipartBody(t, filePart("a.wav", []byte("")))
	pad := n - len(base)
	if pad < 1 {
		t.Fatalf("limit %d too small for multipart overhead %d", n, len(base))
	}
	ctype, body := multipartBody(t, filePart("a.wav", make([]byte, pad)))
	// The boundary is random but fixed length, so the size is stable.
	if len(body) != n {
		t.Fatalf("built %d bytes, want %d", len(body), n)
	}
	return ctype, body
}

func TestUploadLimitBoundary(t *testing.T) {
	const limit = 2000
	e := newEnv(t, Config{MaxUploadBytes: limit})

	ctype, atLimit := bodyOfLen(t, limit)
	if code, _, body := post(t, e.url(), ctype, atLimit); code != 200 {
		t.Fatalf("Content-Length == limit: %d %s", code, body)
	}
	ctype, over := bodyOfLen(t, limit+1)
	code, _, body := post(t, e.url(), ctype, over)
	if code != 413 {
		t.Fatalf("Content-Length == limit+1: %d %s", code, body)
	}
	errMessage(t, body, "invalid_request_error")

	ctype, atLimit = bodyOfLen(t, limit)
	if code, _, body := rawRequest(t, e.addr(), chunkedRequest(ctype, atLimit, 100)); code != 200 {
		t.Fatalf("chunked == limit: %d %s", code, body)
	}
	ctype, over = bodyOfLen(t, limit+1)
	if code, _, body := rawRequest(t, e.addr(), chunkedRequest(ctype, over, 100)); code != 413 {
		t.Fatalf("chunked == limit+1: %d %s", code, body)
	}
	if n := e.runner.count(); n != 2 {
		t.Fatalf("runner called %d times, want 2 (the two at-limit bodies)", n)
	}
	if left := e.tmpEntries(t); len(left) != 0 {
		t.Fatalf("temp dirs left: %v", left)
	}
}

func TestUploadOverLimitAfterClosingBoundary(t *testing.T) {
	// A byte after the final boundary still counts against the limit.
	const limit = 2000
	e := newEnv(t, Config{MaxUploadBytes: limit})
	ctype, body := bodyOfLen(t, limit)
	over := append(append([]byte{}, body...), '\n')
	if code, _, out := rawRequest(t, e.addr(), chunkedRequest(ctype, over, 100)); code != 413 {
		t.Fatalf("%d %s", code, out)
	}
	if n := e.runner.count(); n != 0 {
		t.Fatalf("runner called %d times", n)
	}
}

func TestContentLengthOverLimitIsRejectedUnread(t *testing.T) {
	e := newEnv(t, Config{MaxUploadBytes: 1000})
	ctype, _ := multipartBody(t, filePart("a.wav", []byte("x")))
	// Declares 1 GB and sends nothing; the answer must not wait for the body.
	req := "POST " + route + " HTTP/1.1\r\nHost: x\r\nContent-Length: 1000000000\r\nContent-Type: " + ctype + "\r\n\r\n"
	code, _, body := rawRequest(t, e.addr(), req)
	if code != 413 {
		t.Fatalf("%d %s", code, body)
	}
	if len(e.tmpEntries(t)) != 0 {
		t.Fatal("temp dir created for a rejected request")
	}
}

func TestInputErrorIs400ServerErrorIs500(t *testing.T) {
	e := newEnv(t, Config{})
	e.runner.script = func(context.Context, string) (pipeline.Result, error) {
		return pipeline.Result{}, &pipeline.InputError{Msg: "could not decode audio", Err: errors.New("exit status 1: /tmp/parakeet-1/input.wav: Invalid data")}
	}
	code, _, body := postParts(t, e, filePart("a.wav", []byte("x")))
	if code != 400 {
		t.Fatalf("%d %s", code, body)
	}
	if msg := errMessage(t, body, "invalid_request_error"); msg != "could not decode audio" {
		t.Fatalf("message %q", msg)
	}
	if !strings.Contains(e.logs.String(), "/tmp/parakeet-1/input.wav: Invalid data") {
		t.Fatalf("decoder detail missing from the log: %q", e.logs.String())
	}

	e.runner.script = func(context.Context, string) (pipeline.Result, error) {
		return pipeline.Result{}, errors.New("engine exploded: details")
	}
	code, _, body = postParts(t, e, filePart("a.wav", []byte("x")))
	if code != 500 {
		t.Fatalf("%d %s", code, body)
	}
	if msg := errMessage(t, body, "server_error"); msg != "transcription failed" {
		t.Fatalf("message %q", msg)
	}
	if !strings.Contains(e.logs.String(), "engine exploded: details") {
		t.Fatalf("detail missing from the log: %q", e.logs.String())
	}
}

// startPost sends a small valid upload in the background and returns a channel
// with the status code (0 on a transport error).
func startPost(t *testing.T, e *env, ctx context.Context) <-chan int {
	t.Helper()
	ch := make(chan int, 1)
	ctype, body := multipartBody(t, filePart("a.wav", []byte("x")))
	req, err := http.NewRequestWithContext(ctx, "POST", e.url(), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", ctype)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			ch <- 0
			return
		}
		resp.Body.Close()
		ch <- resp.StatusCode
	}()
	return ch
}

func blockingRunner(e *env) (release func()) {
	ch := make(chan struct{})
	e.runner.script = func(ctx context.Context, _ string) (pipeline.Result, error) {
		select {
		case <-ch:
			return sample(), nil
		case <-ctx.Done():
			return pipeline.Result{}, ctx.Err()
		}
	}
	return func() { close(ch) }
}

func recv(t *testing.T, ch <-chan int) int {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a response")
		return -1
	}
}

func TestQueueFull(t *testing.T) {
	e := newEnv(t, Config{MaxQueue: 1})
	release := blockingRunner(e)
	a := startPost(t, e, context.Background())
	<-e.runner.started // A is running
	b := startPost(t, e, context.Background())
	e.wait(t, "waiting") // A's
	e.wait(t, "waiting") // B's: now one running + one waiting

	code, hdr, body := postParts(t, e, filePart("a.wav", []byte("x")))
	if code != 503 {
		t.Fatalf("third request: %d %s", code, body)
	}
	if ra := hdr.Get("Retry-After"); ra != "5" {
		t.Fatalf("Retry-After %q", ra)
	}
	errMessage(t, body, "server_error")

	release()
	if c := recv(t, a); c != 200 {
		t.Fatalf("A: %d", c)
	}
	if c := recv(t, b); c != 200 {
		t.Fatalf("B: %d", c)
	}
	if left := e.tmpEntries(t); len(left) != 0 {
		t.Fatalf("temp dirs left: %v", left)
	}
}

// A place is taken before the body is read: a request stuck mid-upload counts
// against the queue.
func TestQueueCountsUploadsInProgress(t *testing.T) {
	e := newEnv(t, Config{MaxQueue: 0})
	ctype, _ := multipartBody(t, filePart("a.wav", []byte("x")))
	conn, err := net.Dial("tcp", e.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Headers promise 500 bytes; none follow.
	fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: 500\r\nContent-Type: %s\r\n\r\n", route, ctype)
	e.wait(t, "entered")
	code, hdr, _ := postParts(t, e, filePart("a.wav", []byte("x")))
	if code != 503 || hdr.Get("Retry-After") != "5" {
		t.Fatalf("%d, Retry-After %q", code, hdr.Get("Retry-After"))
	}
}

func TestQueuedClientLeaves(t *testing.T) {
	e := newEnv(t, Config{MaxQueue: 1})
	release := blockingRunner(e)
	a := startPost(t, e, context.Background())
	<-e.runner.started
	ctxB, cancelB := context.WithCancel(context.Background())
	b := startPost(t, e, ctxB)
	e.wait(t, "waiting") // A's
	e.wait(t, "waiting") // B's
	cancelB()
	e.wait(t, "done") // B's handler has returned; its place is free
	if c := recv(t, b); c != 0 {
		t.Fatalf("B: got status %d, want a transport error", c)
	}

	c := startPost(t, e, context.Background())
	e.wait(t, "waiting") // C was accepted into the freed place
	if code, _, _ := postParts(t, e, filePart("a.wav", []byte("x"))); code != 503 {
		t.Fatalf("queue should be full again, got %d", code)
	}
	release()
	if code := recv(t, a); code != 200 {
		t.Fatalf("A: %d", code)
	}
	if code := recv(t, c); code != 200 {
		t.Fatalf("C: %d", code)
	}
	if n := e.runner.count(); n != 2 {
		t.Fatalf("runner calls: %d, want 2 (B never ran)", n)
	}
}

func TestDisconnectCancelsRun(t *testing.T) {
	e := newEnv(t, Config{})
	ctxDone := make(chan error, 1)
	e.runner.script = func(ctx context.Context, _ string) (pipeline.Result, error) {
		<-ctx.Done()
		ctxDone <- ctx.Err()
		return pipeline.Result{}, fmt.Errorf("decode: %w", ctx.Err())
	}
	ctx, cancel := context.WithCancel(context.Background())
	resp := startPost(t, e, ctx)
	<-e.runner.started
	cancel()
	select {
	case err := <-ctxDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runner ctx error %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner context was not cancelled after the client left")
	}
	recv(t, resp)
	e.wait(t, "done")
	if left := e.tmpEntries(t); len(left) != 0 {
		t.Fatalf("temp dirs left: %v", left)
	}
	if !strings.Contains(e.logs.String(), "canceled") {
		t.Fatalf("log: %q", e.logs.String())
	}
}

func TestDisconnectMidUpload(t *testing.T) {
	e := newEnv(t, Config{})
	ctype, body := multipartBody(t, filePart("a.wav", make([]byte, 1000)))
	conn, err := net.Dial("tcp", e.addr())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\nContent-Type: %s\r\n\r\n", route, len(body), ctype)
	conn.Write(body[:len(body)/2])
	conn.Close()
	e.wait(t, "done")
	if n := e.runner.count(); n != 0 {
		t.Fatalf("runner called %d times", n)
	}
	if left := e.tmpEntries(t); len(left) != 0 {
		t.Fatalf("temp dirs left: %v", left)
	}
}

func TestTempDirRemoved(t *testing.T) {
	e := newEnv(t, Config{})
	good := filePart("a.wav", []byte("x"))

	check := func(label string, wantCode int, parts ...part) {
		t.Helper()
		if code, _, body := postParts(t, e, parts...); code != wantCode {
			t.Fatalf("%s: %d %s", label, code, body)
		}
		if left := e.tmpEntries(t); len(left) != 0 {
			t.Fatalf("%s: temp dirs left: %v", label, left)
		}
	}
	check("success", 200, good)

	e.runner.script = func(context.Context, string) (pipeline.Result, error) {
		return pipeline.Result{}, errors.New("boom")
	}
	check("runner error", 500, good)
	e.runner.script = func(context.Context, string) (pipeline.Result, error) {
		return pipeline.Result{}, &pipeline.InputError{Msg: "audio is empty"}
	}
	check("input error", 400, good)
	check("bad format", 400, field("response_format", "xml"), good)
	check("missing file", 400, field("model", "m"))
}

func TestShutdownRemovesInFlightTempDir(t *testing.T) {
	e := newEnv(t, Config{})
	release := make(chan struct{})
	e.runner.script = func(context.Context, string) (pipeline.Result, error) {
		<-release // ignores ctx on purpose
		return sample(), nil
	}
	resp := startPost(t, e, context.Background())
	<-e.runner.started
	if n := len(e.tmpEntries(t)); n != 1 {
		t.Fatalf("%d temp dirs while running, want 1", n)
	}
	if idle := e.srv.Shutdown(100 * time.Millisecond); idle {
		t.Fatal("Shutdown reported idle with a stuck runner")
	}
	if left := e.tmpEntries(t); len(left) != 0 {
		t.Fatalf("temp dirs left after Shutdown: %v", left)
	}
	close(release)
	recv(t, resp)
}

func TestShutdownCancelsRunningAndQueued(t *testing.T) {
	e := newEnv(t, Config{MaxQueue: 1})
	blockingRunner(e) // never released: only ctx ends it
	a := startPost(t, e, context.Background())
	<-e.runner.started
	b := startPost(t, e, context.Background())
	e.wait(t, "waiting")
	e.wait(t, "waiting")
	if idle := e.srv.Shutdown(5 * time.Second); !idle {
		t.Fatal("Shutdown not idle although the runner honours ctx")
	}
	// The client is still connected, so both get a 503.
	if c := recv(t, a); c != 503 {
		t.Fatalf("running request: %d", c)
	}
	if c := recv(t, b); c != 503 {
		t.Fatalf("queued request: %d", c)
	}
	if code, _, _ := postParts(t, e, filePart("a.wav", []byte("x"))); code != 503 {
		t.Fatalf("request after Shutdown: %d", code)
	}
	if n := e.runner.count(); n != 1 {
		t.Fatalf("runner calls: %d, want 1", n)
	}
	if left := e.tmpEntries(t); len(left) != 0 {
		t.Fatalf("temp dirs left: %v", left)
	}
}

func TestLogHasNoTextOrFilename(t *testing.T) {
	e := newEnv(t, Config{})
	secret := sample()
	secret.Chunks[0].Text = " SECRETWORD again."
	secret.Chunks[0].Tokens = []transcript.Token{
		{Text: " SECRETWORD", Start: 0, End: 1, WordStart: true},
		{Text: " again", Start: 1, End: 2, WordStart: true},
		{Text: ".", Start: 2, End: 2},
	}
	e.runner.script = func(context.Context, string) (pipeline.Result, error) { return secret, nil }
	file := filePart("private-name.m4a", []byte("0123456789"))

	code, _, body := postParts(t, e, field("response_format", "text"), file)
	if code != 200 || !strings.Contains(body, "SECRETWORD") {
		t.Fatalf("%d %q", code, body)
	}
	e.runner.script = func(context.Context, string) (pipeline.Result, error) {
		return pipeline.Result{}, errors.New("transcribe chunk at 0.0 s: engine failed")
	}
	postParts(t, e, file)
	e.runner.script = func(context.Context, string) (pipeline.Result, error) {
		return pipeline.Result{}, &pipeline.InputError{Msg: "audio is empty"}
	}
	postParts(t, e, file)
	postParts(t, e, field("prompt", strings.Repeat("a", 5000)), file)

	logs := e.logs.String()
	for _, bad := range []string{"SECRETWORD", "private-name", "m4a"} {
		if strings.Contains(logs, bad) {
			t.Errorf("log contains %q:\n%s", bad, logs)
		}
	}
	line := regexp.MustCompile(`(?m)^parakeet-server: 10 bytes, 4\.0 s audio, 1 chunk\(s\), 0 empty, \d+\.\d s, 2 words$`)
	if !line.MatchString(logs) {
		t.Errorf("no stats line in log:\n%s", logs)
	}
}

// A waiter can win the run slot after Shutdown cancelled the root but before
// the AfterFunc cancelled its own context. It must not start work.
func TestWaiterAfterShutdownDoesNotRun(t *testing.T) {
	e := newEnv(t, Config{})
	e.srv.hook = func(ev string) {
		if ev == "waiting" {
			e.srv.cancelRoot()
		}
		e.events <- ev
	}
	code, _, body := postParts(t, e, filePart("a.wav", []byte("x")))
	if code != 503 {
		t.Fatalf("%d %s", code, body)
	}
	if n := e.runner.count(); n != 0 {
		t.Fatalf("runner calls: %d, want 0", n)
	}
}

// A request that gets past the first shutdown check but creates its temp dir
// after Shutdown's cleanup removes the dir itself and gets a 503.
func TestTempDirAfterShutdownIsRefused(t *testing.T) {
	e := newEnv(t, Config{})
	e.srv.hook = func(ev string) {
		if ev == "entered" {
			e.srv.Shutdown(0)
		}
		e.events <- ev
	}
	code, _, body := postParts(t, e, filePart("a.wav", []byte("x")))
	if code != 503 {
		t.Fatalf("%d %s", code, body)
	}
	if left := e.tmpEntries(t); len(left) != 0 {
		t.Fatalf("temp dirs left: %v", left)
	}
	if n := e.runner.count(); n != 0 {
		t.Fatalf("runner calls: %d, want 0", n)
	}
	if e.srv.track(filepath.Join(e.tmp, "x")) {
		t.Fatal("track accepted a dir after Shutdown")
	}
}
