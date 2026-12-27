VERSION ?= dev
OS := $(shell go env GOOS)
ifneq (,$(filter windows,$(OS)))
  BIN := ada.exe
else
  BIN := ada
endif
LDFLAGS := -X github.com/miantiao-me/ada/src.Version=$(VERSION)
MODFILE := -modfile=build/ada.mod

.PHONY: prepare build test staticcheck smoke e2e bench bench-startup bench-check
prepare:
	GOOS="$$(go env GOHOSTOS)" GOARCH="$$(go env GOHOSTARCH)" go run ./third_party/moejs

build: prepare
	CGO_ENABLED=0 go build $(MODFILE) -trimpath -ldflags "$(LDFLAGS)" -o build/$(BIN) ./cmd/ada

test: prepare
	go test $(MODFILE) ./...

# Staticcheck loads packages through go list and cannot pass -modfile directly.
staticcheck: prepare
	@set -e; work=$$(mktemp -d); trap 'rm -rf "$$work"' EXIT; \
	moejs=$$(go list $(MODFILE) -m -f '{{.Dir}}' github.com/MoeForge/moejs); \
	export GOWORK="$$work/go.work"; \
	go work init "$$PWD" "$$moejs"; \
	staticcheck ./...

smoke: build
	bash tests/smoke.sh ./build/$(BIN) "$(VERSION)"

e2e: build
	bash tests/e2e.sh ./build/$(BIN)

bench: build
	python3 benchmarks/run.py --binary build/$(BIN)
	go test $(MODFILE) -bench . -benchmem ./benchmarks > build/bench-go.txt
	cat build/bench-go.txt

bench-startup: build
	python3 benchmarks/run.py --binary build/$(BIN) --startup --output build/bench-startup.json

bench-check: build
	@test -n "$(BASELINE)" || (echo "Set BASELINE to a prior bench.json"; exit 2)
	python3 benchmarks/run.py --binary build/$(BIN) --baseline "$(BASELINE)" --output build/bench-check.json
