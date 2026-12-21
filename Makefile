.PHONY: build test integration measure fmt image

WHISPER_CPP_DIR ?= $(HOME)/opt/whisper.cpp
LIBDIR ?= $(WHISPER_CPP_DIR)/build/bin
RPATH ?= $(LIBDIR)
PARAKEET_MODEL ?=
PARAKEET_JFK ?= $(WHISPER_CPP_DIR)/samples/jfk.wav

export CGO_CFLAGS = -I$(WHISPER_CPP_DIR)/include -I$(WHISPER_CPP_DIR)/ggml/include
export CGO_LDFLAGS = -L$(LIBDIR) -lparakeet -lggml -lggml-base -Wl,-rpath,$(RPATH)

build:
	go build -o bin/parakeet-server ./cmd/parakeet-server

test:
	CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test ./...

integration: build
	@if [ -z "$(PARAKEET_MODEL)" ]; then echo "set PARAKEET_MODEL"; exit 1; fi
	PARAKEET_BIN=$(CURDIR)/bin/parakeet-server PARAKEET_MODEL=$(PARAKEET_MODEL) PARAKEET_JFK=$(PARAKEET_JFK) \
		go test -count=1 -timeout 30m -v ./integration

measure: build
	PARAKEET_BIN=$(CURDIR)/bin/parakeet-server PARAKEET_MODEL=$(PARAKEET_MODEL) PARAKEET_JFK=$(PARAKEET_JFK) \
		scripts/measure-memory.sh

fmt:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "$$out"; exit 1; fi

image:
	podman build -t parakeet-server:dev .
	podman build --build-arg BACKEND=cpu -t parakeet-server:dev-cpu .
