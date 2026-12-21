package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

type fakeInfo struct{ dir bool }

func (fakeInfo) Name() string         { return "m" }
func (fakeInfo) Size() int64          { return 1 }
func (fakeInfo) Mode() os.FileMode    { return 0o644 }
func (fakeInfo) ModTime() time.Time   { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.dir }
func (fakeInfo) Sys() any             { return nil }
func okLook(s string) (string, error) { return "/usr/bin/" + s, nil }
func okStat(string) (os.FileInfo, error) {
	return fakeInfo{}, nil
}

func TestConfigDefaults(t *testing.T) {
	c, err := parseConfig([]string{"--port", "1", "--model", "m"}, okLook, okStat)
	if err != nil {
		t.Fatal(err)
	}
	if c.Host != "127.0.0.1" || c.Port != 1 || c.Model != "m" || c.Threads != 8 {
		t.Errorf("basic defaults: %+v", c)
	}
	if c.ChunkMax != 120 || c.ChunkMin != 60 || c.SilenceDB != -35 || c.SilenceS != 0.3 {
		t.Errorf("chunk defaults: %+v", c)
	}
	if c.MaxQueue != 4 || c.MaxUploadMB != 200 || c.MaxUploadBytes() != 200*1024*1024 {
		t.Errorf("limit defaults: %+v", c)
	}
	if c.TmpDir != os.TempDir() || c.NoGPU || c.GPUDevice != 0 || c.AllowEmpty || c.Verbose || c.Version {
		t.Errorf("other defaults: %+v", c)
	}
	if c.FFmpegPath != "/usr/bin/ffmpeg" {
		t.Errorf("ffmpeg path %q", c.FFmpegPath)
	}
}

func TestConfigSingleDashToo(t *testing.T) {
	c, err := parseConfig([]string{"-port", "9000", "-model", "m", "-no-gpu", "-chunk-max=50", "-chunk-min", "25"}, okLook, okStat)
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != 9000 || !c.NoGPU || c.ChunkMax != 50 || c.ChunkMin != 25 {
		t.Errorf("%+v", c)
	}
}

func TestConfigVersionNeedsNothing(t *testing.T) {
	c, err := parseConfig([]string{"--version"}, func(string) (string, error) { return "", errors.New("no") },
		func(string) (os.FileInfo, error) { return nil, os.ErrNotExist })
	if err != nil || !c.Version {
		t.Fatalf("c=%+v err=%v", c, err)
	}
}

func TestConfigErrors(t *testing.T) {
	noFile := func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	dirStat := func(string) (os.FileInfo, error) { return fakeInfo{dir: true}, nil }
	noFFmpeg := func(string) (string, error) { return "", errors.New("not found") }
	base := []string{"--port", "1", "--model", "m"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }
	cases := []struct {
		name string
		args []string
		look func(string) (string, error)
		stat func(string) (os.FileInfo, error)
		want string
	}{
		{"missing port", []string{"--model", "m"}, okLook, okStat, "--port"},
		{"missing model", []string{"--port", "1"}, okLook, okStat, "--model"},
		{"model absent", base, okLook, noFile, "model"},
		{"model is dir", base, okLook, dirStat, "model"},
		{"no ffmpeg", base, noFFmpeg, okStat, "ffmpeg"},
		{"chunk-min 0", with("--chunk-min", "0"), okLook, okStat, "chunk-min"},
		{"chunk-min >= chunk-max", with("--chunk-min", "120"), okLook, okStat, "chunk-min"},
		{"chunk-max < 1", with("--chunk-max", "0.5", "--chunk-min", "0.2"), okLook, okStat, "chunk-max"},
		{"silence-s 0", with("--silence-s", "0"), okLook, okStat, "silence-s"},
		{"max-queue < 0", with("--max-queue", "-1"), okLook, okStat, "max-queue"},
		{"max-upload-mb 0", with("--max-upload-mb", "0"), okLook, okStat, "max-upload-mb"},
		{"threads 0", with("--threads", "0"), okLook, okStat, "threads"},
		{"port 0", []string{"--port", "0", "--model", "m"}, okLook, okStat, "--port"},
		{"port too big", []string{"--port", "70000", "--model", "m"}, okLook, okStat, "--port"},
		{"junk extra arg", with("extra"), okLook, okStat, "unexpected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfig(tc.args, tc.look, tc.stat)
			if err == nil {
				t.Fatal("want error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q lacks %q", err, tc.want)
			}
			var fe *flagError
			if errors.As(err, &fe) {
				t.Errorf("validation error must not be a flagError (exit 1, not 2): %v", err)
			}
		})
	}
}

func TestConfigFlagSyntaxError(t *testing.T) {
	_, err := parseConfig([]string{"--nope"}, okLook, okStat)
	var fe *flagError
	if !errors.As(err, &fe) {
		t.Fatalf("want flagError, got %v", err)
	}
}

func TestWriteSilenceWAV(t *testing.T) {
	p := t.TempDir() + "/s.wav"
	if err := writeSilenceWAV(p, 16000); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != 44+32000 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		t.Errorf("bad wav: len %d", len(b))
	}
}
