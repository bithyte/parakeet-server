#!/usr/bin/env bash
# Builds libparakeet for a release archive on Linux or macOS.
# Usage: WHISPER_CPP_DIR=/path/to/whisper.cpp scripts/build-whisper.sh TARGET
# TARGET is linux-x64-vulkan, linux-x64-cpu or darwin-arm64-metal. The Windows
# build needs MSVC and lives in .github/workflows/release.yml.
set -euo pipefail

target=${1:?usage: build-whisper.sh TARGET}
: "${WHISPER_CPP_DIR:?set WHISPER_CPP_DIR}"

flags=(
	-DCMAKE_BUILD_TYPE=Release
	-DBUILD_SHARED_LIBS=ON
	-DCMAKE_BUILD_WITH_INSTALL_RPATH=ON
	-DGGML_NATIVE=OFF
	-DGGML_OPENMP=OFF # no libgomp to install or ship
	-DWHISPER_BUILD_EXAMPLES=OFF
	-DWHISPER_BUILD_TESTS=OFF
	-DWHISPER_BUILD_SERVER=OFF
	-DWHISPER_BUILD_IS_DEV=OFF
)
# On Linux the backends are modules loaded at startup: the CPU one is picked
# to match the machine, and a missing libvulkan means CPU, not a dead binary.
linux=(-DCMAKE_INSTALL_RPATH='$ORIGIN' -DGGML_BACKEND_DL=ON -DGGML_CPU_ALL_VARIANTS=ON)
case $target in
linux-x64-vulkan) flags+=("${linux[@]}" -DGGML_VULKAN=ON) ;;
linux-x64-cpu) flags+=("${linux[@]}") ;;
darwin-arm64-metal)
	flags+=(-DCMAKE_INSTALL_RPATH=@loader_path -DGGML_METAL=ON -DGGML_METAL_EMBED_LIBRARY=ON
		-DCMAKE_OSX_ARCHITECTURES=arm64 -DCMAKE_OSX_DEPLOYMENT_TARGET="${MACOSX_DEPLOYMENT_TARGET:-14.0}")
	;;
*)
	echo "unknown target $target" >&2
	exit 1
	;;
esac

jobs=$(getconf _NPROCESSORS_ONLN)
cmake -S "$WHISPER_CPP_DIR" -B "$WHISPER_CPP_DIR/build" "${flags[@]}"
# Backend modules aren't dependencies of the parakeet target, so build all.
cmake --build "$WHISPER_CPP_DIR/build" -j "$jobs"
