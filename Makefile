VERSION ?= dev
OS := $(shell go env GOOS)
ifneq (,$(filter windows,$(OS)))
  BIN := ada.exe
else
  BIN := ada
endif
LDFLAGS := -s -w -X github.com/miantiao-me/ada/src.Version=$(VERSION)
OUTPUT ?= build/$(BIN)
export CGO_ENABLED := 1
TAGS := sqlite_omit_load_extension
ifeq ($(OS),darwin)
  TAGS := $(TAGS),libsqlite3
  # Search the SDK before the driver's optional Homebrew paths.
  SDK := $(shell xcrun --sdk macosx --show-sdk-path)
  export CGO_CPPFLAGS := -I$(SDK)/usr/include $(CGO_CPPFLAGS)
  export CGO_LDFLAGS := -L$(SDK)/usr/lib $(CGO_LDFLAGS)
else ifeq ($(OS),linux)
  TAGS := $(TAGS),netgo,osusergo
  LDFLAGS += -linkmode=external '-extldflags=-static -s'
endif
MODFILE := -modfile=build/ada.mod
GOARGS := $(MODFILE) -tags=$(TAGS)
# Limit inlining outside the JS execution engine and the turn loop.
SIZEFLAGS := -gcflags=github.com/MoeForge/moejs/...=-l -gcflags=github.com/MoeForge/moejs/engine= \
	-gcflags=github.com/klauspost/compress/...=-l -gcflags=mvdan.cc/sh/v3/...=-l \
	-gcflags=github.com/santhosh-tekuri/jsonschema/v6/...=-l -gcflags=github.com/modelcontextprotocol/go-sdk/...=-l

.PHONY: prepare build test staticcheck e2e bench bench-startup bench-check
prepare:
	CGO_ENABLED=0 GOOS="$$(go env GOHOSTOS)" GOARCH="$$(go env GOHOSTARCH)" go run ./third_party/moejs

build: prepare
	go build $(GOARGS) $(SIZEFLAGS) -trimpath -ldflags "$(LDFLAGS)" -o "$(OUTPUT)" ./cmd/ada

test: prepare
	go test $(GOARGS) $(TESTFLAGS) ./...

# Staticcheck loads packages through go list and cannot pass -modfile directly.
staticcheck: prepare
	@set -e; work=$$(mktemp -d); trap 'rm -rf "$$work"' EXIT; \
	moejs=$$(go list $(MODFILE) -m -f '{{.Dir}}' github.com/MoeForge/moejs); \
	export GOWORK="$$work/go.work"; \
	go work init "$$PWD" "$$moejs"; \
	staticcheck -tags=$(TAGS) ./...

e2e: build
	bash tests/e2e.sh ./build/$(BIN)

bench: build
	python3 benchmarks/run.py --binary build/$(BIN) --runs 31
	go test $(GOARGS) $(SIZEFLAGS) -run '^$$' -bench . -benchmem ./benchmarks ./src > build/bench-go.txt
	cat build/bench-go.txt

bench-startup: build
	python3 benchmarks/run.py --binary build/$(BIN) --startup --output build/bench-startup.json

bench-check: build
	@test -n "$(BASELINE)" || (echo "Set BASELINE to a prior bench.json"; exit 2)
	python3 benchmarks/run.py --binary build/$(BIN) --runs 31 --baseline "$(BASELINE)" --output build/bench-check.json
