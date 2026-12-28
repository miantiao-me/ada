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
# Limit inlining outside the JS execution engine and the turn loop.
SIZEFLAGS := -gcflags=github.com/MoeForge/moejs/...=-l -gcflags=github.com/MoeForge/moejs/engine= \
	-gcflags=github.com/klauspost/compress/...=-l -gcflags=mvdan.cc/sh/v3/...=-l \
	-gcflags=github.com/santhosh-tekuri/jsonschema/v6/...=-l -gcflags=github.com/modelcontextprotocol/go-sdk/...=-l

.PHONY: build test staticcheck e2e bench bench-startup bench-check
build:
	go build -tags=$(TAGS) $(SIZEFLAGS) -trimpath -ldflags "$(LDFLAGS)" -o "$(OUTPUT)" ./cmd/ada

test:
	go test -tags=$(TAGS) $(TESTFLAGS) ./...

staticcheck:
	staticcheck -tags=$(TAGS) ./...

e2e: build
	bash tests/e2e.sh ./build/$(BIN)

bench: build
	python3 benchmarks/run.py --binary build/$(BIN) --runs 31
	go test -tags=$(TAGS) $(SIZEFLAGS) -run '^$$' -bench . -benchmem ./benchmarks ./src > build/bench-go.txt
	cat build/bench-go.txt

bench-startup: build
	python3 benchmarks/run.py --binary build/$(BIN) --startup --output build/bench-startup.json

bench-check: build
	@test -n "$(BASELINE)" || (echo "Set BASELINE to a prior bench.json"; exit 2)
	python3 benchmarks/run.py --binary build/$(BIN) --runs 31 --baseline "$(BASELINE)" --output build/bench-check.json
