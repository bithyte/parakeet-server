.PHONY: test fmt

test:
	CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test ./...

fmt:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "$$out"; exit 1; fi
