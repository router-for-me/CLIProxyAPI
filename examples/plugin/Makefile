MODE ?= dual
GROUP ?= all
GENERATED := model auth frontend-auth executor protocol-format request-translator request-normalizer response-translator response-normalizer thinking usage cli management-api host-callback
SPECIAL := codex-service-tier frontend-auth-exclusive host-callback-auth-files request-lifecycle scheduler
STREAMS := host-model-callback claude-web-search-router
families_generated := $(GENERATED)
families_special := $(SPECIAL)
families_streams := $(STREAMS)
families_simple := simple
families_all := $(GENERATED) simple $(SPECIAL) $(STREAMS)
EXAMPLES := $(families_$(GROUP))
ifeq ($(strip $(EXAMPLES)),)
    $(error Unknown group $(GROUP))
endif
BIN_DIR := $(CURDIR)/bin
ifeq ($(MODE),v2)
    BIN_DIR := $(BIN_DIR)/v2
    GO_FLAGS := -tags cpa_v2_only
    C_FLAGS := -DCPA_V2_ONLY=ON
    RUST_FLAGS := --features v2-only
else ifneq ($(MODE),dual)
    $(error Unknown mode $(MODE))
endif
BUILD_DIR := $(BIN_DIR)/build
languages = $(if $(filter $(1),$(SPECIAL) $(STREAMS)),go,go c rust)
UNAME_S := $(shell uname -s)
GOARCH ?= $(strip $(shell go env GOARCH))
GOAMD64 ?= v1
GOARM64 ?= v8.0
ifeq ($(GOARCH),amd64)
GO_PLUGIN_CGO_CFLAGS ?= -march=x86-64
else ifeq ($(GOARCH),arm64)
GO_PLUGIN_CGO_CFLAGS ?= -march=armv8-a
endif

ifeq ($(OS),Windows_NT)
PLUGIN_EXT := dll
RUST_DYLIB_PREFIX :=
RUST_DYLIB_EXT := dll
else ifeq ($(UNAME_S),Darwin)
PLUGIN_EXT := dylib
RUST_DYLIB_PREFIX := lib
RUST_DYLIB_EXT := dylib
else
PLUGIN_EXT := so
RUST_DYLIB_PREFIX := lib
RUST_DYLIB_EXT := so
endif

.SECONDEXPANSION:
.PHONY: build list clean check

build: $(foreach example,$(EXAMPLES),$(foreach lang,$(call languages,$(example)),$(BIN_DIR)/$(example)-$(lang).$(PLUGIN_EXT)))

list:
	@$(foreach example,$(EXAMPLES),$(foreach lang,$(call languages,$(example)),echo $(example)/$(lang);))

check: build
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/generate_examples.py --check
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_examples.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/check_examples.py --mode $(MODE) --group $(GROUP)
	$(MAKE) -s build MODE=v2 GROUP=simple
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/check_examples.py --mode v2 --group simple

clean:
	rm -rf $(BIN_DIR)

$(BIN_DIR):
	mkdir -p $(BIN_DIR)

$(BUILD_DIR):
	mkdir -p $(BUILD_DIR)

$(BIN_DIR)/%-go.$(PLUGIN_EXT): %/go/main.go %/go/go.mod $$(wildcard $$*/go/*.go) $(wildcard internal/bridge/*.go ../../sdk/pluginabi/v2/*.go ../../sdk/pluginabi/v2/pb/*.go ../../sdk/pluginabi/v2/native/* ../../sdk/pluginabi/v2/*.h) | $(BIN_DIR)
	cd $*/go && GOARCH=$(GOARCH) GOAMD64=$(GOAMD64) GOARM64=$(GOARM64) CGO_CFLAGS="$(strip $(GO_PLUGIN_CGO_CFLAGS) $(CGO_CFLAGS))" go build $(GO_FLAGS) -buildmode=c-shared -o $(abspath $@) .
	rm -f $(BIN_DIR)/$*-go.h

$(BIN_DIR)/%-c.$(PLUGIN_EXT): %/c/CMakeLists.txt %/c/src/plugin.c %/c/src/binary.c scripts/binary.h $$(wildcard $$*/c/src/*.h) $(wildcard ../../sdk/pluginabi/v2/*.h ../../sdk/pluginabi/v2/c/*.[ch]) | $(BIN_DIR) $(BUILD_DIR)
	cmake $(C_FLAGS) -S $*/c -B $(BUILD_DIR)/$*/c -DCMAKE_LIBRARY_OUTPUT_DIRECTORY=$(BIN_DIR)
	cmake --build $(BUILD_DIR)/$*/c

$(BIN_DIR)/%-rust.$(PLUGIN_EXT): %/rust/Cargo.toml %/rust/Cargo.lock %/rust/src/lib.rs %/rust/src/binary.rs $$(wildcard $$*/rust/src/*.rs) scripts/binary.rs $(wildcard ../../sdk/pluginabi/v2/rust/src/*.rs) | $(BIN_DIR) $(BUILD_DIR)
	cd $*/rust && CARGO_TARGET_DIR=$(abspath $(BUILD_DIR)/rust) cargo build --release --locked $(RUST_FLAGS)
	cp "$(BUILD_DIR)/rust/release/$(RUST_DYLIB_PREFIX)cliproxy_$(subst -,_,$*)_rust.$(RUST_DYLIB_EXT)" "$@"
