MODULE     := $(shell go list -m)
VERSION    ?= dev
COMMIT     ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null || echo unknown)
BUILD_DATE ?= $(shell git show -s --format=%cI HEAD 2>/dev/null || echo unknown)
LDFLAGS    := -s -w \
	-X $(MODULE)/internal/cli.buildVersion=$(VERSION) \
	-X $(MODULE)/internal/cli.buildCommit=$(COMMIT) \
	-X $(MODULE)/internal/cli.buildDate=$(BUILD_DATE)

.PHONY: fmt-check vet mod-check test test-race build cross smoke-compile web-build clean

fmt-check:
	@test -z "$$(gofmt -l .)" || (echo "unformatted files:" && gofmt -l . && exit 1)

vet:
	go vet ./...

mod-check:
	go mod verify
	go mod tidy -diff

test:
	CGO_ENABLED=0 go test -timeout=5m -count=1 ./...

test-race:
	CGO_ENABLED=1 go test -race -timeout=5m -count=1 ./...

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "$(LDFLAGS)" -o bin/ghdrive ./cmd/ghdrive

cross:
	@mkdir -p dist
	@for target in linux/amd64 linux/arm64 windows/amd64 android/arm64; do \
		os="$${target%/*}"; arch="$${target#*/}"; ext=""; \
		if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		echo "building $$os/$$arch"; \
		CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" go build -trimpath -buildvcs=false -ldflags "$(LDFLAGS)" \
			-o "dist/ghdrive_$${os}_$${arch}$${ext}" ./cmd/ghdrive || exit 1; \
	done

smoke-compile:
	go test -tags=live -c -o /dev/null ./test/smoke/...

web-build:
	cd web && npm run build
	python3 -c 'import hashlib, pathlib, zipfile; root = pathlib.Path("web/dist"); out = pathlib.Path("internal/gui/dist.zip"); files = sorted(p for p in root.rglob("*") if p.is_file()); zf = zipfile.ZipFile(out, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=9); [zf.writestr(zipfile.ZipInfo(p.relative_to(root).as_posix(), (2026, 1, 1, 0, 0, 0)), p.read_bytes(), compress_type=zipfile.ZIP_DEFLATED, compresslevel=9) for p in files]; zf.close(); print("dist.zip bytes:", out.stat().st_size, "sha256:", hashlib.sha256(out.read_bytes()).hexdigest())'

clean:
	rm -rf bin dist web/dist
