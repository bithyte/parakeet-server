#!/usr/bin/env bash
# measure-memory.sh starts a fresh parakeet-server per case inside a
# transient systemd user scope, sends one request and prints a markdown
# table of memory and timing.
#
# Env (make measure sets the first three):
#   PARAKEET_BIN    server binary
#   PARAKEET_MODEL  model file
#   PARAKEET_JFK    jfk.wav
#   BACKENDS        "vulkan cpu" by default
#   CASES           "load jfk 120 1800 120-50 1800-50" by default; 120 and
#                   1800 run with --chunk-max 120 --chunk-min 60, the -50
#                   ones with 50 / 25, load and jfk with the server defaults
#   EXTRA_ARGS      extra server flags for every case
#   VERBOSE=1       run the server with --verbose and print state creation times
#   KEEP_LOGS=dir   copy each server log there
#
# Columns: memory.peak is the scope's cgroup peak (anon plus page cache
# charged to it); VmHWM is the process peak RSS read after the response;
# idle VmRSS and idle cgroup (memory.current) are read 5 s after the
# response (for "load", 5 s after /health). On an integrated GPU the device
# buffers are driver shmem: they count in the cgroup columns, not in RSS.
set -euo pipefail

: "${PARAKEET_BIN:?set PARAKEET_BIN}" "${PARAKEET_MODEL:?set PARAKEET_MODEL}" "${PARAKEET_JFK:?set PARAKEET_JFK}"
BACKENDS=${BACKENDS:-vulkan cpu}
CASES=${CASES:-load jfk 120 1800 120-50 1800-50}
EXTRA_ARGS=${EXTRA_ARGS:-}

for tool in ffmpeg curl systemd-run; do
	command -v "$tool" >/dev/null || { echo "$tool not on PATH" >&2; exit 1; }
done

work=$(mktemp -d "${TMPDIR:-/tmp}/parakeet-measure-XXXXXX")
pid=""
unit=""
cleanup() {
	if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
		kill "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
	fi
	if [ -n "$unit" ]; then
		systemctl --user stop "$unit" 2>/dev/null || true
	fi
	rm -rf "$work"
}
trap cleanup EXIT INT TERM

ff() { ffmpeg -nostdin -hide_banner -loglevel error -y "$@"; }
mkdir -p "$work/in" "$work/tmp"
ff -i "$PARAKEET_JFK" -ar 16000 -ac 1 -c:a pcm_s16le "$work/in/jfk.wav"
ff -stream_loop -1 -i "$PARAKEET_JFK" -t 120 -ar 16000 -ac 1 -c:a pcm_s16le "$work/in/120.wav"
ff -stream_loop -1 -i "$PARAKEET_JFK" -t 1800 -ar 16000 -ac 1 -c:a pcm_s16le "$work/in/1800.wav"

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }
mib() { awk -v b="$1" 'BEGIN { printf "%.0f", b / 1048576 }'; }
kib_mib() { awk -v k="$1" 'BEGIN { printf "%.0f", k / 1024 }'; }
status_kib() { awk -v f="$2:" '$1 == f { print $2 }' "/proc/$1/status"; }

# run_case backend case: prints one table row.
run_case() {
	local backend=$1 c=$2 input="" args=() port log cg peak hwm idle idlecg wall="-" chunks="-" t0 t1
	case $c in
	load) ;;
	jfk) input=$work/in/jfk.wav ;;
	120 | 1800) input=$work/in/$c.wav; args+=(--chunk-max 120 --chunk-min 60) ;;
	120-50 | 1800-50) input=$work/in/${c%-50}.wav; args+=(--chunk-max 50 --chunk-min 25) ;;
	*) echo "unknown case $c" >&2; return 1 ;;
	esac
	[ "$backend" = cpu ] && args+=(--no-gpu)
	[ "${VERBOSE:-}" = 1 ] && args+=(--verbose)
	# shellcheck disable=SC2206
	args+=($EXTRA_ARGS)

	port=$(free_port)
	log=$work/$backend-$c.log
	unit=parakeet-measure-$$-$backend-$c
	systemd-run --user --scope --quiet -p MemoryAccounting=yes --unit="$unit" -- \
		"$PARAKEET_BIN" --port "$port" --model "$PARAKEET_MODEL" --tmp-dir "$work/tmp" "${args[@]}" 2>"$log" &
	pid=$!
	for _ in $(seq 600); do
		curl -sf "http://127.0.0.1:$port/health" >/dev/null 2>&1 && break
		kill -0 "$pid" 2>/dev/null || { cat "$log" >&2; echo "server exited ($backend $c)" >&2; return 1; }
		sleep 0.2
	done
	cg=/sys/fs/cgroup$(cut -d: -f3 "/proc/$pid/cgroup")

	if [ -n "$input" ]; then
		t0=$(date +%s.%N)
		curl -sf -o "$work/out.json" -F "file=@$input" -F model=parakeet \
			"http://127.0.0.1:$port/v1/audio/transcriptions" || { cat "$log" >&2; echo "request failed ($backend $c)" >&2; return 1; }
		t1=$(date +%s.%N)
		wall=$(awk -v a="$t0" -v b="$t1" 'BEGIN { printf "%.1f", b - a }')
		chunks=$(grep -o '[0-9]* chunk(s)' "$log" | tail -1 | cut -d' ' -f1)
	fi
	hwm=$(status_kib "$pid" VmHWM)
	sleep 5
	idle=$(status_kib "$pid" VmRSS)
	idlecg=$(cat "$cg/memory.current")
	peak=$(cat "$cg/memory.peak")

	if [ "${VERBOSE:-}" = 1 ]; then
		grep -o 'state created in [0-9]* ms' "$log" | sed "s/^/$backend $c: /" >&2 || true
	fi
	[ -n "${KEEP_LOGS:-}" ] && cp "$log" "$KEEP_LOGS/"

	kill "$pid"
	wait "$pid" 2>/dev/null || true
	pid=""
	systemctl --user stop "$unit" 2>/dev/null || true
	unit=""

	printf '| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n' "$backend" "$c" "$chunks" \
		"$(mib "$peak")" "$(mib "$idlecg")" "$(kib_mib "$hwm")" "$(kib_mib "$idle")" "$wall" "${EXTRA_ARGS:--}"
}

echo '| backend | case | chunks | memory.peak MiB | idle cgroup MiB | VmHWM MiB | idle VmRSS MiB | wall s | extra args |'
echo '|---|---|---|---|---|---|---|---|---|'
for b in $BACKENDS; do
	for c in $CASES; do
		run_case "$b" "$c"
	done
done
