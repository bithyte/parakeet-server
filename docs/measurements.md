# Memory measurements

Date: 2026-12-21. Model: `ggml-parakeet-tdt-0.6b-v3-q8_0.bin` (638 MiB). whisper.cpp v1.9.5 (commit d1be6fd,
libparakeet reports `1.9.5-dev`). Machine: Intel Core Ultra 9 285H, 30 GiB RAM. Backends: Vulkan on the integrated
Intel Arc GPU (i915), and CPU (`--no-gpu`), 8 threads.

Produced by `make measure PARAKEET_MODEL=...` (`scripts/measure-memory.sh`). Each row is a fresh server in its own
`systemd-run --user --scope -p MemoryAccounting=yes` scope, sent one request with curl. Inputs are made from
`jfk.wav` with ffmpeg: the 11 s clip itself, and 120 s and 30 min (1800 s) loops as 16 kHz mono WAV.

Columns:

- `memory.peak`: the scope's cgroup peak. This is the number to compare with the 2.5 GB target.
- `idle cgroup`: the scope's `memory.current` 5 s after the response (for `load`, 5 s after `/health` answered).
- `VmHWM`, `idle VmRSS`: the process's peak and idle RSS at the same moments.
- `wall`: curl time for the request, upload included.

On this machine the GPU is integrated, so the Vulkan buffers (weights and compute buffers) are i915 shmem objects. They
count in the cgroup (about 670 MiB of shmem right after load) but not in RSS, which is why VmHWM on Vulkan is small.
On a discrete GPU they would live in VRAM instead. The model file's page cache was already resident from earlier
runs, so it is charged to whoever read it first and does not show here; a cold start could add up to 638 MiB of
reclaimable cache to the first scope.

Cases `120` and `1800` run with `--chunk-max 120 --chunk-min 60`, the `-50` cases with `50 / 25`.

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

A first full run before the default change gave the same numbers within a few MiB and a few tenths of a second.

Every setting keeps the 30 min peak under the 2.5 GB target: 1965 MiB on Vulkan and 1709 MiB on CPU with 120 / 60,
1400 MiB and 1168 MiB with 50 / 25. Idle memory does not go back to the after-load level after a long request (about
230 MiB above it on Vulkan with 50 / 25, 120 MiB on CPU); llama-swap's `ttl` is the way to get that back.

## State lifetime

`--verbose` shows a state takes 7 to 14 ms to create on Vulkan and 3 ms on CPU, far below the 100 ms limit. I made a
temporary change that kept one state for the life of the process and reran jfk and 120 s (120 / 60 chunks):

| backend | case | state | memory.peak MiB | idle cgroup MiB | idle VmRSS MiB | wall s |
|---|---|---|---|---|---|---|
| vulkan | jfk | per request | 871 | 733 | 131 | 0.3 |
| vulkan | jfk | long-lived | 965 | 963 | 147 | 0.3 |
| vulkan | 120 | per request | 1632 | 751 | 148 | 3.2 |
| vulkan | 120 | long-lived | 1724 | 1718 | 184 | 3.2 |
| cpu | jfk | per request | 749 | 678 | 737 | 0.8 |
| cpu | jfk | long-lived | 742 | 739 | 799 | 0.5 |
| cpu | 120 | per request | 1484 | 695 | 755 | 7.2 |
| cpu | 120 | long-lived | 1482 | 1478 | 1536 | 7.2 |

With a long-lived state the idle memory stays at the peak of the largest request so far; freeing the state per request
gives back nearly all of it. Decision: keep per-request states. The experiment was reverted.

## Chunk defaults

50 / 25 against 120 / 60 on the 30 min file: peak 1400 vs 1965 MiB on Vulkan (29 % lower) and 1168 vs 1709 MiB on CPU
(32 % lower), and it is faster too (38.1 vs 45.1 s, 89.2 vs 107.5 s). It also stays on the library's fixed 50 s
encoder window instead of the dynamic graph. Decision: the defaults are now `--chunk-max 50 --chunk-min 25`. Shorter
chunks mean more joins (36 instead of 15 for 30 min). Accuracy was not re-measured, but on the looped jfk file 120 / 60
produced 3273 (Vulkan) and 3093 (CPU) words where 50 / 25 produced 3587 on both, and 164 loops of a 22-word clip are
about 3600, so the long chunks seem to drop words.

I also tried pinning `full_params.audio_ctx` to 5000 (a temporary change, applied to every chunk, measured with 50 / 25
only since those cases are all multi-chunk):

| backend | case | audio_ctx | memory.peak MiB | wall s | words |
|---|---|---|---|---|---|
| vulkan | 120-50 | default | 1266 | 2.6 | 241 |
| vulkan | 120-50 | 5000 | 1257 | 3.5 | 277 |
| vulkan | 1800-50 | default | 1400 | 38.1 | 3587 |
| vulkan | 1800-50 | 5000 | 1391 | 38.3 | 3587 |
| cpu | 120-50 | default | 1039 | 5.9 | 241 |
| cpu | 120-50 | 5000 | 1034 | 7.5 | 273 |
| cpu | 1800-50 | default | 1168 | 89.2 | 3587 |
| cpu | 1800-50 | 5000 | 1159 | 88.8 | 3587 |

The peak drops by under 10 MiB, the 120 s file gets slower (its 20 s last chunk pays a full 50 s encode), and the
padded last chunk produced 30 or so extra words on 120 s, which looks like output on the padding. Decision: not adopted;
the experiment was reverted.

## Stop rule

Not triggered: the 30 min peak is under 2.5 GB with every setting tried.
