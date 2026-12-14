.PHONY: build install test vet fmt-check

build:
	mkdir -p bin
	go build -o bin/sparrow ./cmd/sparrow
	ln -sf sparrow bin/spw

install:
	go install ./cmd/sparrow
	@bindir="$$(go env GOBIN)"; \
	if [ -z "$$bindir" ]; then bindir="$$(go env GOPATH)/bin"; fi; \
	ln -sf sparrow "$$bindir/spw" && echo "Installed sparrow and spw -> $$bindir"

test:
	go test -race ./...

vet:
	go vet ./...

fmt-check:
	test -z "$$(gofmt -l .)"
