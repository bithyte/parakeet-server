package server

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// maxFieldBytes caps every non-file form field.
const maxFieldBytes = 4096

// maxFieldValues caps how many values a kept field may collect, so a body of
// many tiny parts cannot grow memory.
const maxFieldValues = 16

// keptFields are the only form fields the server uses. Every other part is
// read through the size check and dropped.
var keptFields = map[string]bool{
	"response_format":           true,
	"language":                  true,
	"timestamp_granularities[]": true,
}

var suffixRE = regexp.MustCompile(`^\.[A-Za-z0-9]{1,9}$`)

// upload is a parsed request body: the file part saved on disk plus the
// other form fields.
type upload struct {
	path   string // <dir>/input<suffix>
	size   int64
	fields map[string][]string
}

// first returns the first value of a field, trimmed, or "".
func (u *upload) first(name string) string {
	if v := u.fields[name]; len(v) > 0 {
		return strings.TrimSpace(v[0])
	}
	return ""
}

// uploadError is a failed upload read with the status to answer. cause goes
// to the log only; msg goes to the client.
type uploadError struct {
	status int
	msg    string
	cause  error
}

func (e *uploadError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %v", e.msg, e.cause)
	}
	return e.msg
}

func (e *uploadError) Unwrap() error { return e.cause }

// isMultipart reports whether the Content-Type is multipart/form-data with a
// boundary.
func isMultipart(contentType string) bool {
	mt, params, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "multipart/form-data" && params["boundary"] != ""
}

// diskWriter marks write failures so they can be told from read failures of
// the request body.
type diskWriter struct{ f *os.File }

type diskError struct{ err error }

func (e *diskError) Error() string { return e.err.Error() }
func (e *diskError) Unwrap() error { return e.err }

func (d diskWriter) Write(p []byte) (int, error) {
	n, err := d.f.Write(p)
	if err != nil {
		err = &diskError{err}
	}
	return n, err
}

// classify turns an error from reading the body or the file into an
// uploadError.
func classify(err error, limit int64) *uploadError {
	var tooBig *http.MaxBytesError
	var disk *diskError
	switch {
	case errors.As(err, &tooBig):
		return &uploadError{status: http.StatusRequestEntityTooLarge, msg: tooLargeMsg(limit), cause: err}
	case errors.As(err, &disk):
		return &uploadError{status: http.StatusInternalServerError, msg: "transcription failed", cause: err}
	}
	return &uploadError{status: http.StatusBadRequest, msg: "invalid multipart body", cause: err}
}

func tooLargeMsg(limit int64) string {
	return fmt.Sprintf("upload must be 1..%d bytes", limit)
}

// readUpload streams the multipart body of r. The part named "file" is
// written to dir; every other part is a form field of at most maxFieldBytes.
// Parts may come in any order. body must already be size-limited.
func readUpload(body io.Reader, contentType, dir string, limit int64) (*upload, *uploadError) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, &uploadError{status: http.StatusBadRequest, msg: "invalid Content-Type", cause: err}
	}
	mr := multipart.NewReader(body, params["boundary"])
	up := &upload{fields: map[string][]string{}}
	haveFile := false
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, classify(err, limit)
		}
		name := part.FormName()
		switch {
		case name == "file" && !haveFile:
			haveFile = true
			up.path = filepath.Join(dir, "input"+suffixOf(part.FileName()))
			n, err := saveFile(up.path, part)
			if err != nil {
				return nil, classify(err, limit)
			}
			up.size = n
		case name == "file":
			// A second file part is ignored.
			if _, err := io.Copy(io.Discard, part); err != nil {
				return nil, classify(err, limit)
			}
		default:
			val, err := io.ReadAll(io.LimitReader(part, maxFieldBytes+1))
			if err != nil {
				return nil, classify(err, limit)
			}
			if len(val) > maxFieldBytes {
				return nil, &uploadError{status: http.StatusBadRequest,
					msg: fmt.Sprintf("form field too large (max %d bytes)", maxFieldBytes)}
			}
			if !keptFields[name] {
				continue
			}
			if len(up.fields[name]) >= maxFieldValues {
				return nil, &uploadError{status: http.StatusBadRequest,
					msg: fmt.Sprintf("too many values for form field (max %d)", maxFieldValues)}
			}
			up.fields[name] = append(up.fields[name], string(val))
		}
	}
	// Anything after the closing boundary still counts against the limit.
	if _, err := io.Copy(io.Discard, body); err != nil {
		return nil, classify(err, limit)
	}
	if !haveFile || up.size == 0 {
		return nil, &uploadError{status: http.StatusBadRequest, msg: "missing 'file' part"}
	}
	return up, nil
}

func saveFile(path string, r io.Reader) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, &diskError{err}
	}
	n, err := io.Copy(diskWriter{f}, r)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = &diskError{cerr}
	}
	return n, err
}

// suffixOf returns the extension of the client's filename if it is a plain
// ".ext" of 1 to 9 letters or digits, else "". It is only a hint for ffmpeg.
func suffixOf(filename string) string {
	ext := filepath.Ext(filepath.Base(filename))
	if suffixRE.MatchString(ext) {
		return ext
	}
	return ""
}
