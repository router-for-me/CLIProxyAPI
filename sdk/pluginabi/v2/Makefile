.PHONY: generate-go check-layout

generate-go:
	mkdir -p pb
	protoc --go_out=pb --go_opt=paths=source_relative contract.proto

check-layout:
	$(CC) -std=c11 -Werror -fsyntax-only testdata/layout.c

.PHONY: generate check-generated check-bindings
export CARGO_TARGET_DIR ?= $(CURDIR)/../../../.superpowers/sdd/abi-build/target

generate: generate-go
	protoc --c_out=c contract.proto
	cargo run --locked --quiet --manifest-path tools/Cargo.toml -- rust/src
	mv rust/src/cpa.rs rust/src/contract.rs

check-generated:
	@set -e; d=$$(mktemp -d); trap 'rm -rf "$$d"' EXIT; \
	protoc --go_out="$$d" --go_opt=paths=source_relative --c_out="$$d" contract.proto; \
	cargo run --quiet --locked --manifest-path tools/Cargo.toml -- "$$d"; \
	cmp pb/contract.pb.go "$$d/contract.pb.go"; cmp c/contract.pb-c.c "$$d/contract.pb-c.c"; \
	cmp c/contract.pb-c.h "$$d/contract.pb-c.h"; cmp rust/src/contract.rs "$$d/cpa.rs"

check-bindings: check-layout check-generated
	@set -e; d=$$(mktemp -d); trap 'rm -rf "$$d"' EXIT; \
	$(CC) -std=c11 $$(pkg-config --cflags libprotobuf-c) c/*.c testdata/roundtrip.c $$(pkg-config --libs libprotobuf-c) -o "$$d/test"; "$$d/test"
	cargo test --quiet --locked --manifest-path rust/Cargo.toml
