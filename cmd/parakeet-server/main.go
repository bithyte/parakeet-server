// Command parakeet-server is an OpenAI-style speech-to-text HTTP server
// backed by NVIDIA Parakeet through whisper.cpp's libparakeet.
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/bithyte/parakeet-server/internal/audio"
	"github.com/bithyte/parakeet-server/internal/parakeet"
	"github.com/bithyte/parakeet-server/internal/pipeline"
	"github.com/bithyte/parakeet-server/internal/server"
)

const serverVersion = "0.1.0"

// baseTimeout is added to each chunk's own duration to get its deadline.
const baseTimeout = 120 * time.Second

// ffmpegCheckTimeout is generous because a first start can be slow, with a
// cold disk or a virus scanner in the way.
const ffmpegCheckTimeout = 30 * time.Second

type config struct {
	Host        string
	Port        int
	Model       string
	Threads     int
	ChunkMax    float64
	ChunkMin    float64
	SilenceDB   float64
	SilenceS    float64
	MaxUploadMB int
	MaxQueue    int
	TmpDir      string
	NoGPU       bool
	GPUDevice   int
	AllowEmpty  bool
	Verbose     bool
	Version     bool

	FFmpegPath string // resolved from PATH
}

// MaxUploadBytes is the limit on the whole request body in bytes.
func (c config) MaxUploadBytes() int64 { return int64(c.MaxUploadMB) * 1024 * 1024 }

// flagError is a command line syntax error (unknown flag, bad value). main
// exits 2 for it, 1 for every other startup failure. For -h the text is the
// usage and help is true.
type flagError struct {
	msg  string
	help bool
}

func (e *flagError) Error() string { return e.msg }

// parseConfig parses and validates args (without the program name).
// lookPath and stat are os/exec.LookPath and os.Stat in production.
func parseConfig(args []string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) (config, error) {
	var c config
	var buf bytes.Buffer
	fs := flag.NewFlagSet("parakeet-server", flag.ContinueOnError)
	fs.SetOutput(&buf)
	fs.StringVar(&c.Host, "host", "127.0.0.1", "address to bind")
	fs.IntVar(&c.Port, "port", 0, "port to listen on (required)")
	fs.StringVar(&c.Model, "model", "", "path to the ggml Parakeet model (required)")
	fs.IntVar(&c.Threads, "threads", 8, "CPU threads")
	fs.Float64Var(&c.ChunkMax, "chunk-max", 50, "longest chunk in seconds")
	fs.Float64Var(&c.ChunkMin, "chunk-min", 25, "shortest chunk in seconds before looking for a silence")
	fs.Float64Var(&c.SilenceDB, "silence-db", -35, "silence threshold in dBFS")
	fs.Float64Var(&c.SilenceS, "silence-s", 0.3, "minimum silence length in seconds")
	fs.IntVar(&c.MaxUploadMB, "max-upload-mb", 200, "upload size limit in MiB")
	fs.IntVar(&c.MaxQueue, "max-queue", 4, "requests allowed to wait before 503")
	fs.StringVar(&c.TmpDir, "tmp-dir", os.TempDir(), "directory for uploaded files")
	fs.BoolVar(&c.NoGPU, "no-gpu", false, "run on the CPU only")
	fs.IntVar(&c.GPUDevice, "gpu-device", 0, "GPU device index")
	fs.BoolVar(&c.AllowEmpty, "allow-empty", false, "accept empty transcripts for non-silent audio")
	fs.BoolVar(&c.Verbose, "verbose", false, "log library output")
	fs.BoolVar(&c.Version, "version", false, "print versions and exit")
	if err := fs.Parse(args); err != nil {
		return config{}, &flagError{msg: strings.TrimSpace(buf.String()), help: errors.Is(err, flag.ErrHelp)}
	}
	if c.Version {
		return c, nil
	}
	switch {
	case fs.NArg() > 0:
		return config{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case c.Port == 0:
		return config{}, errors.New("--port is required")
	case c.Port < 1 || c.Port > 65535:
		return config{}, fmt.Errorf("--port %d out of range 1-65535", c.Port)
	case c.Model == "":
		return config{}, errors.New("--model is required")
	case c.Threads <= 0:
		return config{}, errors.New("--threads must be > 0")
	case c.ChunkMax < 1:
		return config{}, errors.New("--chunk-max must be >= 1 s")
	case !(c.ChunkMin > 0 && c.ChunkMin < c.ChunkMax):
		return config{}, errors.New("need 0 < --chunk-min < --chunk-max")
	case c.SilenceS <= 0:
		return config{}, errors.New("--silence-s must be > 0")
	case c.MaxUploadMB <= 0:
		return config{}, errors.New("--max-upload-mb must be > 0")
	case c.MaxQueue < 0:
		return config{}, errors.New("--max-queue must be >= 0")
	}
	if fi, err := stat(c.Model); err != nil || fi.IsDir() {
		return config{}, fmt.Errorf("model file not found: %s", c.Model)
	}
	p, err := lookPath("ffmpeg")
	if err != nil {
		return config{}, errors.New("ffmpeg not found on PATH")
	}
	c.FFmpegPath = p
	return c, nil
}

func main() {
	log.SetPrefix("parakeet-server: ")
	log.SetFlags(log.LstdFlags)
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	cfg, err := parseConfig(args, exec.LookPath, os.Stat)
	if err != nil {
		var fe *flagError
		if errors.As(err, &fe) {
			fmt.Fprintln(os.Stderr, fe.msg)
			if fe.help {
				return 0
			}
			return 2
		}
		log.Print(err)
		return 1
	}
	if cfg.Version {
		fmt.Printf("parakeet-server %s (libparakeet %s)\n", serverVersion, parakeet.Version())
		return 0
	}

	// Loading the model takes seconds, so find out about a broken ffmpeg first.
	decoder := audio.FFmpeg{Path: cfg.FFmpegPath}
	ctx, cancel := context.WithTimeout(context.Background(), ffmpegCheckTimeout)
	err = decoder.Check(ctx)
	cancel()
	if err != nil {
		log.Print(err)
		return 1
	}

	// ggml's threads spin while they wait for each other, so with more threads
	// than CPUs a chunk that takes a second can take minutes.
	if n := runtime.NumCPU(); cfg.Threads > n {
		log.Printf("using %d threads instead of %d, one per CPU", n, cfg.Threads)
		cfg.Threads = n
	}

	t0 := time.Now()
	model, err := parakeet.Load(cfg.Model, parakeet.Options{
		Threads: cfg.Threads, UseGPU: !cfg.NoGPU, GPUDevice: cfg.GPUDevice, Verbose: cfg.Verbose,
	})
	if err != nil {
		log.Printf("load model: %v", err)
		return 1
	}
	gpu := "gpu=off"
	if !cfg.NoGPU {
		gpu = fmt.Sprintf("gpu=on device=%d", cfg.GPUDevice)
	}
	log.Printf("libparakeet %s, %s, devices %v, n_audio_ctx %d, loaded in %.2f s",
		parakeet.Version(), gpu, parakeet.Devices(), model.AudioCtx(), time.Since(t0).Seconds())

	tr := &pipeline.Transcriber{
		Engine:  model,
		Decoder: decoder,
		Config: pipeline.Config{
			Chunk: audio.ChunkConfig{
				ChunkMin: cfg.ChunkMin, ChunkMax: cfg.ChunkMax,
				SilenceDB: cfg.SilenceDB, SilenceS: cfg.SilenceS,
			},
			AllowEmpty:  cfg.AllowEmpty,
			BaseTimeout: baseTimeout,
		},
	}

	t0 = time.Now()
	if err := selfTest(tr, cfg.TmpDir); err != nil {
		log.Printf("self-test failed: %v", err)
		model.Close()
		return 1
	}
	log.Printf("self-test ok in %.2f s", time.Since(t0).Seconds())

	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port)))
	if err != nil {
		log.Printf("listen: %v", err)
		model.Close()
		return 1
	}
	srv := server.New(server.Config{
		MaxUploadBytes: cfg.MaxUploadBytes(), TmpDir: cfg.TmpDir, MaxQueue: cfg.MaxQueue,
	}, tr)
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 30 * time.Second}

	// NotifyContext installs real handlers, so this also works as PID 1.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Printf("listening on %s", ln.Addr())

	select {
	case err := <-serveErr:
		log.Printf("serve: %v", err)
		srv.Shutdown(time.Second)
		return 1
	case <-ctx.Done():
	}
	log.Print("shutting down")
	// Stop accepting and drop idle connections; busy ones are not waited for.
	sctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	hs.Shutdown(sctx)
	cancel()
	idle := srv.Shutdown(5 * time.Second)
	// Give handlers that only have their 503 left to write a moment to send
	// it, then cut connections still mid-upload; the internal server cannot
	// interrupt body reads.
	sctx, cancel = context.WithTimeout(context.Background(), time.Second)
	hs.Shutdown(sctx)
	cancel()
	hs.Close()
	if idle {
		model.Close()
	} else {
		log.Print("transcription still running after 5 s; exiting without freeing the model")
	}
	return 0
}

// selfTest runs 1 s of silence through ffmpeg and the engine. Silence may
// legitimately transcribe to nothing, so empty results are allowed here.
func selfTest(tr *pipeline.Transcriber, tmpDir string) error {
	dir, err := os.MkdirTemp(tmpDir, "parakeet-selftest-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "silence.wav")
	if err := writeSilenceWAV(p, audio.SampleRate); err != nil {
		return err
	}
	t := *tr
	t.Config.AllowEmpty = true
	ctx, cancel := context.WithTimeout(context.Background(), baseTimeout)
	defer cancel()
	_, err = t.Run(ctx, p)
	return err
}

// writeSilenceWAV writes n zero samples as a 16 kHz mono 16-bit WAV.
func writeSilenceWAV(path string, n int) error {
	data := uint32(n * 2)
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, 36+data)
	b.WriteString("WAVEfmt ")
	for _, v := range []any{
		uint32(16), uint16(1), uint16(1), uint32(audio.SampleRate), uint32(audio.SampleRate * 2), uint16(2), uint16(16),
	} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, data)
	b.Write(make([]byte, data))
	return os.WriteFile(path, b.Bytes(), 0o600)
}
