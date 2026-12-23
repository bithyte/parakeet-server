#!/usr/bin/env bash
# Builds parakeet-server against a built whisper.cpp and packs a release
# archive into dist/. The binary and its libs sit in one directory and find
# each other there, so the archive runs from wherever it's unpacked.
# Usage: WHISPER_CPP_DIR=/path/to/whisper.cpp scripts/package.sh TARGET
# TARGET is linux-x64-vulkan, linux-x64-cpu, darwin-arm64-metal,
# windows-x64-cuda12 or windows-x64-vulkan (the last two from Git Bash, with
# LIBDIR holding exactly the DLLs to ship, runtimes included, as release.yml
# collects them).
set -euo pipefail
shopt -s nullglob

target=${1:?usage: package.sh TARGET}
: "${WHISPER_CPP_DIR:?set WHISPER_CPP_DIR}"
cd "$(dirname "$0")/.."

version=$(sed -n 's/^const serverVersion = "\(.*\)"$/\1/p' cmd/parakeet-server/main.go)
[ -n "$version" ] || { echo "serverVersion not found in main.go" >&2; exit 1; }
name=parakeet-server-v$version-$target
libdir=${LIBDIR:-$WHISPER_CPP_DIR/build/bin}
out=dist/$name
rm -rf "$out" "$out.tar.gz" "$out.zip"
mkdir -p "$out"

exe=parakeet-server
ldflags="-L$libdir -lparakeet -lggml -lggml-base"
case $target in
linux-*)
	ldflags+=' -Wl,-rpath,$ORIGIN'
	# Only the soname files; the modules have no version suffix.
	libs=("$libdir"/lib{parakeet,ggml,ggml-base}.so.{[0-9],[0-9][0-9]} "$libdir"/libggml-cpu-*.so)
	want=(libparakeet.so libggml.so libggml-base.so libggml-cpu-x64.so libggml-cpu-haswell.so)
	if [ "$target" = linux-x64-vulkan ]; then
		libs+=("$libdir"/libggml-vulkan.so)
		want+=(libggml-vulkan.so)
	fi
	;;
darwin-*)
	export MACOSX_DEPLOYMENT_TARGET=${MACOSX_DEPLOYMENT_TARGET:-14.0}
	ldflags+=' -Wl,-rpath,@loader_path'
	libs=("$libdir"/lib{parakeet,ggml,ggml-base,ggml-cpu,ggml-blas,ggml-metal}.{[0-9],[0-9][0-9]}.dylib)
	want=(libparakeet. libggml. libggml-base. libggml-cpu. libggml-metal.)
	;;
windows-*)
	exe=parakeet-server.exe
	: "${LIBDIR:?set LIBDIR}"
	libs=("$libdir"/*)
	want=(parakeet.dll ggml.dll ggml-base.dll ggml-cpu-x64.dll ggml-cpu-haswell.dll
		msvcp140.dll vcruntime140.dll vcruntime140_1.dll)
	case $target in
	windows-x64-cuda12) want+=(ggml-cuda.dll cudart64_12.dll cublas64_12.dll cublasLt64_12.dll LICENSE-CUDA) ;;
	windows-x64-vulkan) want+=(ggml-vulkan.dll) ;;
	*)
		echo "unknown target $target" >&2
		exit 1
		;;
	esac
	;;
*)
	echo "unknown target $target" >&2
	exit 1
	;;
esac

CGO_ENABLED=1 \
	CGO_CFLAGS="-O2 -I$WHISPER_CPP_DIR/include -I$WHISPER_CPP_DIR/ggml/include" \
	CGO_LDFLAGS="$ldflags" \
	go build -trimpath -o "$out/$exe" ./cmd/parakeet-server

cp -L "${libs[@]}" "$out/"
cp LICENSE "$out/LICENSE"
cp "$WHISPER_CPP_DIR/LICENSE" "$out/LICENSE-whisper.cpp"
for f in "${want[@]}"; do
	found=("$out/$f"*)
	[ ${#found[@]} -gt 0 ] || { echo "$f is missing from $out" >&2; exit 1; }
done

# A DLL that's neither shipped nor part of Windows or the GPU driver stops the
# server (or, for ggml-cuda.dll and ggml-vulkan.dll, silently the GPU) on a
# clean machine.
if [[ $target == windows-* ]]; then
	shipped=$(cd "$out" && ls | tr '[:upper:]' '[:lower:]')
	bad=0
	for f in "$out/$exe" "$out"/{parakeet,ggml*}.dll; do
		imports=$(objdump -p "$f" | sed -n 's/.*DLL Name: *\([^ \r]*\).*/\1/p' | tr '[:upper:]' '[:lower:]')
		[ -n "$imports" ] || { echo "no imports read from $f" >&2; exit 1; }
		for dll in $imports; do
			case $dll in
			kernel32.dll | advapi32.dll | msvcrt.dll | ucrtbase.dll | api-ms-win-* | nvcuda.dll | vulkan-1.dll) continue ;;
			esac
			grep -qxF "$dll" <<<"$shipped" || { echo "$f needs $dll, which isn't shipped" >&2; bad=1; }
		done
	done
	[ "$bad" = 0 ] || exit 1
	(cd dist && 7z a -tzip -mx=5 "$name.zip" "$name" >/dev/null)
else
	tar -C dist -czf "$out.tar.gz" "$name"
fi
ls -l "$out" "dist/"
