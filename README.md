# parakeet-server

An HTTP server for NVIDIA Parakeet TDT speech-to-text. It speaks OpenAI's `POST /v1/audio/transcriptions`, so Open WebUI,
llama-swap, the OpenAI SDKs and plain curl scripts can use Parakeet without changes. It's a single Go binary that links
whisper.cpp's `libparakeet` in-process (the model stays loaded between requests) and shells out to `ffmpeg` to decode
uploads. Long input is cut at silences into chunks, so memory stays bounded however long the recording is.

Go standard library only, no third-party modules. Prebuilt for Linux (Vulkan or CPU), macOS (Metal) and Windows (CUDA or
Vulkan).

## Install

[Releases](https://github.com/bithyte/parakeet-server/releases) have an archive per target and a `SHA256SUMS` file:

| archive | backend | needs, besides `ffmpeg` on `PATH` |
|---|---|---|
| `parakeet-server-v*-linux-x64-vulkan.tar.gz` | Vulkan | glibc 2.34, libstdc++ (GCC 11), `libvulkan.so.1` and a Vulkan driver |
| `parakeet-server-v*-linux-x64-cpu.tar.gz` | CPU | glibc 2.34, libstdc++ (GCC 11) |
| `parakeet-server-v*-darwin-arm64-metal.tar.gz` | Metal | macOS 14, Apple silicon |
| `parakeet-server-v*-windows-x64-cuda12.zip` | CUDA 12 | an NVIDIA driver that supports CUDA 12 (the CUDA and MSVC runtime DLLs are in the archive, which makes it large) |
| `parakeet-server-v*-windows-x64-vulkan.zip` | Vulkan | a GPU driver with Vulkan support (AMD, Intel or NVIDIA) |

Each unpacks to one directory with the binary and its libraries side by side. Move that directory anywhere, but keep the
files together. Models are a separate download, see [Build](#build).

On Windows, take the CUDA archive for an NVIDIA GPU and the Vulkan one for anything else, or if you want the smaller
download. With more than one GPU (a laptop with integrated and discrete graphics, say) the server uses device 0; if the
startup log shows that's the wrong one, pass `--gpu-device 1`.

If the GPU driver or loader is missing, the Linux and Windows builds still start and run on the CPU. The startup log lists
the devices found. The macOS binaries aren't notarized: a browser download gets quarantined, and
`xattr -dr com.apple.quarantine <dir>` clears that. Downloads with curl aren't affected.

## Build

These steps are for Linux.

You need Go, gcc, `ffmpeg` on `PATH` at runtime, and a whisper.cpp checkout built with shared libraries (tag v1.9.6 is what
the image uses; `include/parakeet.h` is identical in v1.9.5):

```sh
cd /path/to/whisper.cpp
cmake -B build -DBUILD_SHARED_LIBS=ON -DGGML_VULKAN=ON   # drop GGML_VULKAN for CPU only
cmake --build build --config Release -j --target parakeet

cd /path/to/parakeet-server
make build WHISPER_CPP_DIR=/path/to/whisper.cpp
bin/parakeet-server --version
```

`make build` sets the cgo flags from `WHISPER_CPP_DIR` and bakes the library directory (`$(WHISPER_CPP_DIR)/build/bin`) into
the binary's rpath. Override `LIBDIR` or `RPATH` if the libs live somewhere else. Models come from
[`ggml-org/parakeet-GGUF`](https://huggingface.co/ggml-org/parakeet-GGUF); the numbers below use
`ggml-parakeet-tdt-0.6b-v3-q8_0.bin`.

```sh
bin/parakeet-server --port 8080 --model /path/to/ggml-parakeet-tdt-0.6b-v3-q8_0.bin
curl -s localhost:8080/v1/audio/transcriptions -F file=@audio.m4a
```

Other targets: `make test` (no cgo, no whisper.cpp, no ffmpeg, no model needed), `make fmt`,
`make integration PARAKEET_MODEL=/path/to/model.bin` (needs ffmpeg, the libs and the model), and
`make measure PARAKEET_MODEL=/path/to/model.bin` (regenerates the memory table, needs systemd user scopes).

### Container image

```sh
make image    # parakeet-server:dev (Vulkan) and parakeet-server:dev-cpu
```

That runs `podman build` twice; the second one passes `--build-arg BACKEND=cpu`. The Dockerfile builds whisper.cpp v1.9.6
(`WHISPER_CPP_TAG` build arg), then the Go binary, and the runtime stage is Ubuntu 24.04 with `ffmpeg`, `libgomp1` and (Vulkan
image only) `libvulkan1` and Mesa's Vulkan drivers. It runs as user 65534.

```sh
podman run --rm -p 8080:8080 \
    --read-only --cap-drop=ALL --security-opt no-new-privileges --tmpfs /tmp \
    -v /path/to/models:/models:ro \
    --device /dev/dri --group-add keep-groups \
    parakeet-server:dev \
    --host 0.0.0.0 --port 8080 --tmp-dir /tmp --model /models/ggml-parakeet-tdt-0.6b-v3-q8_0.bin
```

`--host 0.0.0.0` is needed for the published port to reach the server inside the container. For the CPU image, use
`parakeet-server:dev-cpu` and drop `--device` and `--group-add`. With rootless podman, leaving out
`--group-add keep-groups` makes the render node unreadable and the server silently falls back to the CPU (the startup log
shows `gpu=on device=N` or `gpu=off`, and the ggml devices found; no GPU among them means it's on the CPU).

## Flags

Go's `flag` package accepts `-port` and `--port` alike.

| flag | default | meaning |
|---|---|---|
| `--host` | `127.0.0.1` | address to bind |
| `--port` | required | port to listen on |
| `--model` | required | path to the ggml Parakeet model |
| `--threads` | 8 | CPU threads, at most one per CPU |
| `--no-gpu` | off | run on the CPU only |
| `--gpu-device` | 0 | GPU device index |
| `--chunk-max` | 50 | longest chunk in seconds |
| `--chunk-min` | 25 | shortest chunk in seconds before looking for a silence |
| `--silence-db` | -35 | silence threshold in dBFS |
| `--silence-s` | 0.3 | minimum silence length in seconds |
| `--max-upload-mb` | 200 | upload size limit in MiB (whole HTTP body, multipart overhead included) |
| `--max-queue` | 4 | requests allowed to wait before 503 |
| `--tmp-dir` | system temp dir (`/tmp` on Linux) | directory for uploaded files |
| `--allow-empty` | off | accept empty transcripts for non-silent audio |
| `--verbose` | off | log library output |
| `--version` | | print versions and exit |

Uploads sit on disk under `--tmp-dir` while they're processed, so the worst case there is `(max-queue + 1) * max-upload-mb`.

Startup checks the flags, checks that `ffmpeg` runs, loads the model and runs a self-test (1 s of silence through the
whole path) before it listens. Any failure logs one line and exits 1 (a flag syntax error exits 2). SIGTERM or SIGINT stops
accepting, aborts the running transcription and exits (works as PID 1).

Windows has no SIGTERM. Stop the server with Ctrl+C, or from another program by starting it in its own process group and
sending `CTRL_BREAK_EVENT`. `TerminateProcess` (what most "kill" calls do there) skips the cleanup, so uploads being
processed stay behind in `--tmp-dir`.

## API

### `POST /v1/audio/transcriptions`

`multipart/form-data`, with `Content-Length` or chunked transfer encoding. One transcription runs at a time; others wait
(up to `--max-queue`).

| field | handling |
|---|---|
| `file` | required; anything ffmpeg can read, including video files (the audio track is used) |
| `response_format` | `json` (default), `text`, `verbose_json`, `srt`, `vtt`; anything else is 400 |
| `timestamp_granularities[]` | `word` adds a `words` array to `verbose_json` |
| `language` | echoed as `language` in `verbose_json`, not used for decoding |
| `model`, `prompt`, `temperature` | accepted and ignored |

| format | body | content type |
|---|---|---|
| `json` | `{"text": "..."}` | `application/json; charset=utf-8` |
| `text` | text and a newline | `text/plain; charset=utf-8` |
| `verbose_json` | OpenAI-shaped: `task`, `language`, `duration`, `text`, `segments`, optional `words` | `application/json; charset=utf-8` |
| `srt` | numbered cues | `text/plain; charset=utf-8` |
| `vtt` | `WEBVTT` plus cues | `text/vtt; charset=utf-8` |

Segments are built from word timings: a segment closes after a word ending in `.`, `?` or `!`, and before it would pass 10 s
or 80 characters. Segments never span a chunk boundary.

Errors look like `{"error":{"message":"...","type":"invalid_request_error"}}`; `type` is `server_error` for 5xx.

| code | when |
|---|---|
| 400 | not multipart, missing or empty `file`, bad `response_format`, audio that can't be decoded, no audio at all |
| 404 | any other path |
| 411 | neither `Content-Length` nor chunked |
| 413 | empty body or over `--max-upload-mb` |
| 500 | the engine failed, or a long stretch of loud audio came back with no words (see `--allow-empty`) |
| 503 | `--max-queue` requests already waiting (with `Retry-After`), or the server is shutting down |

If ffmpeg exits with an error after it has already produced audio (a truncated or corrupt upload, say), the request returns
200 with the transcript of what was decoded, and the server logs one line. A decoder killed mid-file is 500. A file with no
audio at all is 400. Silence or noise that produces no words
is a normal 200 with empty text. A chunk of at least 10 s with more than half its 25 ms frames above the silence threshold
and no words is retried once starting 0.5 s later, and treated as a failure if that is empty too.

### `GET /health`, `GET /v1/audio/transcriptions/health`

200 `{"status":"ok"}`. The port only opens after the self-test passed. Health checks answer while a transcription runs.

## llama-swap

```yaml
"parakeet":
  cmd: /opt/parakeet/bin/parakeet-server --port ${PORT} --model /models/ggml-parakeet-tdt-0.6b-v3-q8_0.bin --threads 8
  checkEndpoint: /v1/audio/transcriptions/health
  unlisted: true
  ttl: 600
```

Point `cmd` at wherever you installed the binary (its libs need to be findable, see Build). In the container, use
`podman run ...` as the `cmd` with `--port ${PORT}` and the matching `-p`.

## Memory

Measured with `ggml-parakeet-tdt-0.6b-v3-q8_0.bin` on an Intel Core Ultra 9 285H with 30 GiB RAM, 8 threads, Vulkan on the
integrated Arc GPU and CPU (`--no-gpu`). Each row is a fresh server in its own cgroup scope, sent one request. `jfk` is
the 11 s whisper.cpp sample; `120` and `1800` are loops of it (120 s and 30 min); the `-50` rows use 50 / 25 chunks, the
others 120 / 60. Full method and more tables are in [docs/measurements.md](docs/measurements.md).

| backend | case | chunks | memory.peak MiB | idle cgroup MiB | VmHWM MiB | idle VmRSS MiB | wall s |
|---|---|---|---|---|---|---|---|
| vulkan | load | - | 783 | 711 | 108 | 108 | - |
| vulkan | jfk | 1 | 872 | 734 | 131 | 131 | 0.3 |
| vulkan | 120 | 1 | 1632 | 751 | 174 | 148 | 3.1 |
| vulkan | 1800 | 15 | 1965 | 1029 | 367 | 347 | 45.1 |
| vulkan | 120-50 | 3 | 1266 | 865 | 185 | 185 | 2.6 |
| vulkan | 1800-50 | 36 | 1400 | 942 | 261 | 261 | 38.1 |
| cpu | load | - | 684 | 658 | 728 | 718 | - |
| cpu | jfk | 1 | 750 | 678 | 806 | 737 | 0.5 |
| cpu | 120 | 1 | 1484 | 691 | 1536 | 750 | 7.2 |
| cpu | 1800 | 15 | 1709 | 845 | 1693 | 902 | 107.5 |
| cpu | 120-50 | 3 | 1039 | 705 | 1081 | 764 | 5.9 |
| cpu | 1800-50 | 36 | 1168 | 779 | 1156 | 837 | 89.2 |

`memory.peak` is the cgroup peak. On an integrated GPU the Vulkan buffers are shmem charged to the cgroup but not to RSS,
which is why VmHWM looks small on Vulkan. A discrete GPU would keep them in VRAM. The model file was already in the page
cache for these runs, so a cold start can add up to 638 MiB of reclaimable cache to the first scope.

A 30 min file stays under 2 GB with every setting tried. The defaults are 50 / 25 because they gave a 29 to 32 percent lower
peak than 120 / 60 and were faster, and on a looped test file the longer chunks seemed to drop words (3273 and 3093 words
against 3587 for 50 / 25; the true count is about 3600). Accuracy wasn't measured beyond that.

A state (the library's compute buffers) is created per request and freed afterwards; creating one takes 3 to 14 ms. A
long-lived state was measured and kept the idle memory at the peak of the largest request so far, so it wasn't adopted.

## Known limits

- Abort is coarse. The library only checks the abort flag between graph computes, so a client disconnect or SIGTERM takes
  effect after the current chunk's encode (a few seconds on Vulkan with 120 s chunks; shorter chunks should help, but abort latency wasn't measured here, and CPU is slower). On cancel or abort
  libparakeet logs `parakeet_full_with_state: failed to encode` to stderr even without `--verbose`; it contains no
  transcript text.
- A crash inside ggml kills the process. llama-swap restarts it on the next request; a bare process needs a supervisor.
- Idle memory stays above the after-load level after a long request (about 230 MiB on Vulkan, 120 MiB on CPU with 50 / 25).
  llama-swap's `ttl` unloads the process and gives it back.
- A word spoken across a hard cut (no silence found in the window) can be split or lost.
- Chunk texts are joined with a space; there's no punctuation or casing repair at the joins.
- `language` is echoed, not detected; the library has no getter for it. Parakeet v3 handles 25 European languages on its own.
- A deadline of `120 s + chunk length` per chunk applies, but it is best effort: a compute that never returns keeps the
  server busy until it's killed from outside.
- No authentication or TLS. It binds to loopback by default; put a reverse proxy in front if you bind elsewhere.
- Not covered: streaming, translations, diarization.
- On Windows a decoder killed from outside looks like one that failed by itself, so that request returns 200 with the
  transcript of what was decoded instead of 500. Crashes are still told apart.

Logs go to stderr, one line per request (bytes, audio seconds, chunks, empty chunks, wall time, word count). They never
contain transcript text or upload filenames.

## Releasing

`.github/workflows/ci.yml` runs on every branch push: the unit tests, then all five archives, each one unpacked and run
through part of the integration suite.

To release, set `serverVersion` in `cmd/parakeet-server/main.go` and push a matching `v*` tag. Nothing else starts
`.github/workflows/release.yml`, which does the same as CI and then creates a draft release. The Windows runners have no GPU,
so CUDA and Vulkan are only checked for loading and falling back to the CPU: try those archives on a real machine before
publishing the draft.

whisper.cpp's version comes from `WHISPER_CPP_TAG` in the Dockerfile. The CUDA DLLs are whisper.cpp's own, which it attaches
to `b*` tags rather than `v*` ones. After changing the version, set `WHISPER_BIN_TAG` and `WHISPER_BIN_SHA256` in
`ci.yml` to the `b*` release with the same sources (the workflow fails if they differ). If there's none with a CUDA 12
zip, the `windows-deps` workflow compiles the DLLs in about 45 minutes and keeps them in a `deps-whisper-*` prerelease; its
header says how to use them.

`scripts/build-whisper.sh` and `scripts/package.sh` do the same on your own machine for Linux and macOS.

## License and attribution

The code in this repository is MIT (see [LICENSE](LICENSE)). It links [whisper.cpp](https://github.com/ggml-org/whisper.cpp)
(MIT) and runs NVIDIA's Parakeet models, which are licensed CC-BY-4.0 by NVIDIA; the model files aren't part of this
repository.
