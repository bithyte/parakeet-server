# parakeet-server: spec

Status: draft, 2026-12-21. Reference implementation in `reference/` (copied from the homelab setup where it runs today).

## What it is

A small HTTP server that serves NVIDIA Parakeet TDT speech-to-text through an OpenAI-compatible
`POST /v1/audio/transcriptions` endpoint, on top of whisper.cpp's `parakeet-cli`. Clients that already speak the OpenAI
audio API (Open WebUI, llama-swap, curl scripts, OpenAI SDKs) can use Parakeet without changes.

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

The server fixes all three: HTTP API, silence-aligned chunking, ffmpeg decoding. With chunks of <= 120 s the 1800 s file took
77 s at a 1.9 GB peak (4819 words).

## Goals

- OpenAI-compatible enough for Open WebUI and the OpenAI SDKs' `audio.transcriptions.create`.
- Bounded memory regardless of input length.
- Never return empty text as a success when the audio had speech (detect and report the failure instead).
- Safe to run on a shared host: loopback by default, no persistent files, no transcript text in logs.
- Small and auditable: Python stdlib only, plus external `ffmpeg` and `parakeet-cli` binaries.
- Works as a llama-swap model (`cmd` with `${PORT}`, `checkEndpoint`, stops on SIGTERM).

## Non-goals (for v1)

- Running the model in-process (bindings to libparakeet). The CLI is the stable interface; revisit if per-request process
  start becomes the bottleneck (per-request load not measured separately; an 11 s clip takes ~1.5 s end to end on Vulkan).
- Streaming / realtime transcription, websockets.
- Authentication, TLS, multi-tenant quotas. Put a reverse proxy or the calling app in front.
- Whisper or other models. This is Parakeet only.
- `/v1/audio/translations`, diarization.

## API

### `POST /v1/audio/transcriptions`

`multipart/form-data`, body sent with `Content-Length` or `Transfer-Encoding: chunked` (aiohttp, which Open WebUI uses,
sends chunked).

| field | required | handling |
|---|---|---|
| `file` | yes | any format ffmpeg reads; filename extension is only a hint for ffmpeg (sanitized to `\.[A-Za-z0-9]{1,9}`) |
| `model` | no | accepted, ignored (one model per server process) |
| `language` | no | accepted, ignored (Parakeet v3 detects the language itself, 25 European languages) |
| `response_format` | no | `json` (default): `{"text": "..."}`; `text`: plain text + `\n`. Others: 400 (see open questions) |
| `prompt`, `temperature`, `timestamp_granularities[]` | no | accepted, ignored |

Errors use OpenAI's shape `{"error": {"message": ..., "type": "invalid_request_error" | "server_error"}}`:

| code | when |
|---|---|
| 400 | not multipart, no boundary, missing/empty `file`, undecodable audio, empty audio, bad `response_format`, bad chunked encoding |
| 404 | any other path |
| 411 | neither `Content-Length` nor chunked |
| 413 | body empty or over `--max-upload-mb` |
| 500 | `parakeet-cli` failed, timed out, or wrote no text for a chunk (message is generic; detail goes to the log) |

### `GET /health`, `GET /v1/audio/transcriptions/health`

200 `{"status":"ok"}`. The server only binds its port after a startup self-test passed, so "port open" already means "model
works". Health checks answer while a transcription is running.

## Behaviour

Per request:

1. Write the upload to a fresh private temp dir (`mkdtemp`, under `--tmp-dir`).
2. ffmpeg decodes it to 16 kHz mono s16le WAV.
3. If duration > `--chunk-max` (default 120 s): run ffmpeg `silencedetect` (`--silence-db` -35 dB, `--silence-s` 0.3 s) and cut.
   Rule: each chunk ends at the midpoint of the **last** silence whose midpoint is in `(start + chunk_min, start + chunk_max]`;
   if there is none, hard cut at `start + chunk_max`. Every chunk is therefore <= `chunk_max`. Default `chunk_min` 60 s.
4. Split with the `wave` module (sample-exact, no re-encoding).
5. One `parakeet-cli -m MODEL -t THREADS -np -otxt chunk0000.wav chunk0001.wav ...` run (model loads once), timeout
   `120 s + duration`. Read each `<chunk>.txt`, join non-empty texts with a space.
6. Delete the temp dir (always, also on error).

Concurrency: one transcription at a time (a lock), because memory is the constraint. Other requests wait; health checks don't.

Startup: argument checks (`0 < chunk_min < chunk_max`, model and CLI files exist), then a self-test (1 s of generated silence
through the full path), then listen. Self-test failure exits 1.

Shutdown: exits on SIGTERM (explicit handler, needed when running as PID 1 in a container).

Logging (stderr): one line per request with byte size, audio seconds, chunk count, wall time, word count. Never the text,
never the filename.

## Configuration

CLI flags (reference names and defaults):

| flag | default |
|---|---|
| `--host` | `127.0.0.1` |
| `--port` | required |
| `--model` | required |
| `--cli` | `/opt/whisper/bin/parakeet-cli` (v1: change to `parakeet-cli` on `PATH`) |
| `--threads` | 8 |
| `--chunk-max` / `--chunk-min` | 120 / 60 s |
| `--silence-db` / `--silence-s` | -35 dB / 0.3 s |
| `--max-upload-mb` | 200 |
| `--tmp-dir` | system temp dir |

`ffmpeg` is taken from `PATH`. `parakeet-cli` needs its ggml libs findable (`LD_LIBRARY_PATH` or rpath).

## Security

- Default bind loopback; binding elsewhere is the operator's choice and has no auth.
- Upload size limit enforced while reading (chunked bodies are counted as they arrive).
- No shell: subprocesses get argument lists. Upload filename never reaches a path except as a sanitized extension.
- Temp files live only for the request; nothing persists.
- No transcript text or filenames in logs.
- Runs with a read-only rootfs, no capabilities and a tmpfs `--tmp-dir` (that's how the reference runs; it needs no outbound network).

## Packaging

- Single file `parakeet_server.py`, stdlib only, Python >= 3.10 (tested on 3.14; note `cgi` is gone in 3.13+, so the multipart
  parser is our own).
- Container image: whisper.cpp release image pinned by digest (provides `parakeet-cli` and its libs) + the script. Check whether
  the upstream image includes ffmpeg; the homelab build copies binaries into the llama-swap image, which has ffmpeg.
- Example llama-swap entry in the README:
  ```yaml
  "parakeet":
    cmd: python3 -I /opt/parakeet_server.py --port ${PORT} --model /models/ggml-parakeet-tdt-0.6b-v3-q8_0.bin --threads 8
    checkEndpoint: /v1/audio/transcriptions/health
    unlisted: true
    ttl: 600
  ```

## Testing

- Unit (no binaries needed), from `reference/test_parakeet_server.py`, 18 tests: cut points (no silence, window choice, min
  ignored, max bound), silencedetect parsing (open silence at end), multipart (binary payload byte-exact incl. CRLF, quoted
  boundary, missing boundary), HTTP handler with a fake transcriber (json/text formats, 400/404/411/413, chunked upload,
  chunked over limit, health).
- Integration (needs ffmpeg + parakeet-cli + model, opt-in): self-test, webm/opus and m4a input, a > 120 s file producing
  several chunks, a 30 min file staying under ~2.5 GB peak, SIGTERM exit.
- Accuracy is not this project's job; measured separately (FLEURS en 4.4 % WER, ro 11.8 %, q8_0 Vulkan, ~20x real time).

## Known issues in the reference

- A word spoken exactly across a hard cut (no silence found in the window) can be split or lost.
- Chunk texts are joined with a space; no punctuation/casing repair at joins.
- Empty-text detection is per chunk file existence only: a chunk with speech that comes back empty is not flagged.
- `--cli` default is a homelab path.
- `parse_multipart` reads the whole body into memory (bounded by `--max-upload-mb`).
- Model loads once per request (not measured on its own). Fine for voice notes; adds up for many short requests.

## Open questions

1. `response_format` `verbose_json` / `srt` / `vtt`: does `parakeet-cli` expose timestamps (`-ojf`/`-osrt` like whisper-cli)?
   If yes, chunk offsets must be added back. Needed for subtitle use cases.
2. Speech-but-empty detection: a cheap energy check per chunk, flag chunks with speech energy but no words as an error?
3. Keep the model loaded (persistent `parakeet-cli` process or libparakeet bindings) vs per-request load.
4. Queue limit: reject with 503 when N requests are already waiting, instead of waiting forever?
5. License/attribution text for the README: code MIT? Models are NVIDIA CC-BY-4.0, whisper.cpp MIT.
6. Name of the project/image and where it's published.

## Reference

`reference/parakeet_server.py` and `reference/test_parakeet_server.py` are the code running in the homelab since
2026-12-21 (llama-swap model `parakeet`, Open WebUI's speech-to-text). The test file's import path was adjusted to sit next
to the module; run `python3 -I reference/test_parakeet_server.py`.
