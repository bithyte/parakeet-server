# parakeet-server: spec

Status: implemented, 2026-12-21. This file describes the Go server. The Python reference it started from is in
`reference/`, untouched. Design reasoning is in `docs/superpowers/specs/2026-12-21-parakeet-server-design.md`; measurements are
in `docs/measurements.md`. Usage is in `README.md`.

## What it is

A small HTTP server that serves NVIDIA Parakeet TDT speech-to-text through an OpenAI-compatible
`POST /v1/audio/transcriptions` endpoint. It's written in Go and links whisper.cpp's `libparakeet` in-process through cgo.
Clients that already speak the OpenAI audio API (Open WebUI, llama-swap, curl scripts, OpenAI SDKs) can use Parakeet without
changes.

## The problem

whisper.cpp ships Parakeet support (v1.9.6: `parakeet-cli`, ggml models from `ggml-org/parakeet-GGUF`) but no server:

1. **No HTTP interface.** `parakeet-cli` reads files and writes text. Process managers like llama-swap need a server they can
   start, health-check and route requests to, the way `whisper-server` works for Whisper.
2. **Memory grows about quadratically with input length.** `parakeet-cli` encodes one input in a single pass. Container peaks
   measured with `tdt-0.6b-v3` q8_0 on Vulkan (Intel Arc iGPU, 2026-12-21):

   | audio | peak RAM | output |
   |---|---|---|
   | 60 s | 1.4 GB | ok |
   | 120 s | 1.8 GB | ok |
   | 300 s | 3.9 GB | ok |
   | 600 s | 15.6 GB | ok |
   | 1800 s | 17 GB | **empty text, exit code 0** |

   So a long recording either eats the host's RAM or silently returns nothing.
3. **Input format.** `parakeet-cli` wants 16 kHz mono WAV; browsers send webm/opus, phones m4a, others mp3.

The server fixes all three: HTTP API, silence-aligned chunking, ffmpeg decoding. With the default 50 / 25 s chunks a 30 min
file peaks at 1.4 GB on Vulkan and 1.2 GB on CPU (`docs/measurements.md`).

## Goals

- OpenAI-compatible enough for Open WebUI and the OpenAI SDKs' `audio.transcriptions.create`.
- Bounded memory regardless of input length or upload size.
- Never return empty text as a success when the audio looked like speech.
- Safe to run on a shared host: loopback by default, no persistent files, no transcript text in logs.
- Small and auditable: Go standard library only (no third-party modules), plus cgo for libparakeet and an external `ffmpeg`.
- Works as a llama-swap model (`cmd` with `${PORT}`, `checkEndpoint`, stops on SIGTERM).

## Non-goals (for v1)

- Streaming / realtime transcription, websockets.
- Authentication, TLS, multi-tenant quotas. Put a reverse proxy or the calling app in front.
- Whisper or other models. This is Parakeet only.
- `/v1/audio/translations`, diarization.
- Decoding audio in-process. `ffmpeg` stays an external binary.
- Punctuation or casing repair where chunks are joined.
- Registry publishing, CI, release automation. CUDA, Metal and Windows builds.

## API

### `POST /v1/audio/transcriptions`

`multipart/form-data`, body sent with `Content-Length` or `Transfer-Encoding: chunked`. The size limit counts the whole HTTP
body, multipart overhead included.

| field | required | handling |
|---|---|---|
| `file` | yes | any format ffmpeg reads, video files included (audio track used); written to a temp file, never held in memory |
| `response_format` | no | `json` (default), `text`, `verbose_json`, `srt`, `vtt`; anything else is 400 |
| `timestamp_granularities[]` | no | `word` adds `words` to `verbose_json`; ignored for other formats |
| `language` | no | echoed as `language` in `verbose_json` (else `"unknown"`), not used for decoding |
| `model`, `prompt`, `temperature` | no | accepted, ignored (one model per server process) |

| format | body | content type |
|---|---|---|
| `json` | `{"text": "..."}` | `application/json; charset=utf-8` |
| `text` | text + `\n` | `text/plain; charset=utf-8` |
| `verbose_json` | `task`, `language`, `duration`, `text`, `segments`, optional `words` | `application/json; charset=utf-8` |
| `srt` | numbered cues, `HH:MM:SS,mmm` | `text/plain; charset=utf-8` |
| `vtt` | `WEBVTT` header, cues with `HH:MM:SS.mmm` | `text/vtt; charset=utf-8` |

Word timings come from token times (10 ms units) shifted by the chunk's start offset. Segments are built by the server: close
after a word ending in `.`, `?` or `!`, and before 10 s or 80 characters (counted in runes); never across a chunk boundary.

Errors use OpenAI's shape `{"error": {"message": ..., "type": "invalid_request_error" | "server_error"}}` (`server_error` for
status >= 500):

| code | when |
|---|---|
| 400 | not multipart, no boundary, missing/empty `file`, bad `response_format`, undecodable audio, no audio at all |
| 404 | any other path |
| 411 | neither `Content-Length` nor chunked |
| 413 | body empty or over `--max-upload-mb` |
| 500 | engine failure, per-chunk deadline, or the empty-result rule below (message is generic; detail goes to the log) |
| 503 | `--max-queue` requests already waiting (with `Retry-After`), or shutting down |

If ffmpeg exits with an error after it has produced audio (truncated or corrupt upload), the response is 200 with the partial
transcript and one log line. A decoder killed mid-file is 500. No audio at all is 400 with a fixed message; ffmpeg's
stderr goes to the log, not the client.

### `GET /health`, `GET /v1/audio/transcriptions/health`

200 `{"status":"ok"}`. The server only binds its port after the startup self-test passed, so "port open" already means "model
works". Health checks answer while a transcription is running.

## Behaviour

Per request:

1. Checks that need no body: shutting down, multipart content type, 411, 413 from `Content-Length`.
2. Take a place in the queue; if `--max-queue` requests are already waiting, 503.
3. Stream the multipart body into a private temp dir under `--tmp-dir`. Other fields are capped at a few KB.
4. Validate `response_format`.
5. Wait for the transcription lock (one transcription at a time). A client that disconnects leaves the queue.
6. `ffmpeg -nostdin -hide_banner -loglevel error -i <upload> -vn -ac 1 -ar 16000 -f f32le -`, read as a stream.
7. Streaming chunker: buffer PCM up to `--chunk-max` seconds, or until ffmpeg ends. Cut rule: the chunk ends at the midpoint of
   the **last** silence whose midpoint is in `(chunk_min, chunk_max]` of the buffer; with none, hard cut at `chunk_max`. A
   silence still open at the end of the buffer is ignored. No chunk is ever over `chunk_max`, and at most about `chunk_max`
   seconds of PCM are in memory. Chunks under 0.1 s are zero-padded to 0.1 s.
8. Silence detection is done in Go on the PCM: a run of samples with `|x| <= 10^(silence_db/20)` lasting at least
   `--silence-s`. Same definition as ffmpeg's `silencedetect`.
9. Each chunk runs through libparakeet in a per-request state (created for the request, freed after), under a deadline of
   `120 s + chunk duration`. Token times are shifted by the chunk offset.
10. Build and write the response; one log line; delete the temp dir (always, also on error, panic or cancel); kill ffmpeg if
    still running.

Empty-result rule: a chunk with no words is not an error by itself. It is a 500 only if it is at least 10 s long and more than
half its samples are above the silence threshold. `--allow-empty` turns the check off. Long digital silence is a 200 with
empty text.

Startup: flag checks (`0 < chunk_min < chunk_max`, model file exists, `ffmpeg` on `PATH`), load the model, self-test (1 s of
generated silence through ffmpeg and the engine), then listen. Any failure: one log line, exit 1 (a flag syntax error exits 2).

Shutdown: SIGTERM or SIGINT stops accepting and aborts the running call. If it returns within 5 s the model is freed; either
way the process exits 0 and the temp dir of an in-flight request is removed. Works as PID 1.

Abort is best effort: libparakeet polls the abort flag only between graph computes, so it takes effect after the current
chunk's encode.

Logging (stderr, prefix `parakeet-server: `): one line per request with byte size, audio seconds, chunk count, empty chunks,
wall time, word count. Never the text, never the filename. On cancel or abort libparakeet logs
`parakeet_full_with_state: failed to encode` even without `--verbose` (no text in it).

## Configuration

Flags (the standard `flag` package; `-port` and `--port` both work):

| flag | default |
|---|---|
| `--host` | `127.0.0.1` |
| `--port` | required |
| `--model` | required |
| `--threads` | 8 |
| `--no-gpu` / `--gpu-device` | GPU on / device 0 |
| `--chunk-max` / `--chunk-min` | 50 / 25 s |
| `--silence-db` / `--silence-s` | -35 dB / 0.3 s |
| `--max-upload-mb` | 200 |
| `--max-queue` | 4 |
| `--tmp-dir` | system temp dir |
| `--allow-empty` | off |
| `--verbose` | off (library logs) |
| `--version` | prints server and library versions |

`--cli` from the reference is gone: there's no `parakeet-cli` process. `ffmpeg` is taken from `PATH`. The ggml libs are found
through the binary's rpath (`make build` sets it from `WHISPER_CPP_DIR`; the image uses `$ORIGIN/../lib`).

The 50 / 25 chunk defaults come from measurement (`docs/measurements.md`). The reference used 120 / 60; on a 30 min file 50 / 25
had a 29 to 32 percent lower peak, was faster, and kept more words.

## Security

- Default bind loopback; binding elsewhere is the operator's choice and has no auth.
- Upload size limit enforced while reading (chunked bodies are counted as they arrive); disk use under `--tmp-dir` is bounded
  by `(max-queue + 1) * max-upload-mb`.
- No shell: subprocesses get argument lists. The upload filename is never used.
- Temp files live only for the request; nothing persists.
- No transcript text or filenames in logs.
- The container runs with a read-only rootfs, no capabilities, `no-new-privileges` and a tmpfs `--tmp-dir`, as user 65534. It
  needs no outbound network.

## Packaging

- Go module `parakeet-server`, standard library only, no `go.sum`. Exactly one package (`internal/parakeet`) imports `"C"`;
  a `!cgo` stub lets everything else build and test with `CGO_ENABLED=0`.
- `make build WHISPER_CPP_DIR=...`, `make test`, `make integration PARAKEET_MODEL=...`, `make measure PARAKEET_MODEL=...`,
  `make image`.
- `Dockerfile`: multi-stage, whisper.cpp pinned to v1.9.6, Ubuntu 24.04 runtime with `ffmpeg`. `BACKEND=vulkan` (default,
  image `parakeet-server:dev`) or `BACKEND=cpu` (`parakeet-server:dev-cpu`).
- Example llama-swap entry is in `README.md`.

## Testing

- Unit, `CGO_ENABLED=0 go test ./...`, no whisper.cpp, ffmpeg or model: silence detection, cut points, the streaming chunker,
  the empty-result check, word and segment building, golden outputs for all five formats (including non-ASCII text), the HTTP
  server with a fake engine and decoder (every status code, chunked bodies, upload size boundary, 503, cancel, temp dir
  cleanup). Tests that need ffmpeg skip when it isn't on `PATH`.
- Integration (`make integration`, needs ffmpeg, the libs and a model): self-test, webm/opus and m4a input, a file longer than
  `chunk_max`, truncated upload, abort, SIGTERM exit.
- Memory: `make measure`, results in `docs/measurements.md`.
- Accuracy is not this project's job; measured separately on the reference (FLEURS en 4.4 % WER, ro 11.8 %, q8_0 Vulkan,
  ~20x real time).

## Known limits

- A word spoken exactly across a hard cut (no silence found in the window) can be split or lost.
- Chunk texts are joined with a space; no punctuation or casing repair at joins.
- `language` is echoed, not detected (the library has no getter).
- Abort is coarse (see Behaviour). A crash inside ggml kills the process.
- Idle memory stays above the after-load level after a long request; llama-swap's `ttl` gives it back.
- The per-chunk deadline is best effort: a compute that never returns keeps the lock.

## Resolved questions

1. `verbose_json`, `srt`, `vtt`: yes. libparakeet exposes per-token times, so all three are built in-process.
2. Speech-but-empty detection: the empty-result rule above (energy check per chunk, 10 s minimum).
3. Model reload per request: gone. The model loads once; a state is created per request (3 to 14 ms, measured).
4. Queue limit: `--max-queue`, 503 with `Retry-After`.

## Open questions

1. License: the code is MIT in `LICENSE`, which the owner hasn't confirmed. Models are NVIDIA CC-BY-4.0, whisper.cpp MIT.
2. Name of the project/image and where it's published.

## Reference

`reference/parakeet_server.py` and `reference/test_parakeet_server.py` are the Python implementation running in the homelab
since 2026-12-21 (llama-swap model `parakeet`, Open WebUI's speech-to-text). Kept for history; run
`python3 -I reference/test_parakeet_server.py`. Known issues there that the Go server fixes: empty-text detection per chunk
file only, the `--cli` homelab path, the whole body read into memory, and a model load per request.
