BIN_DIR := bin
VERSION ?= $(shell git describe --abbrev=0 --tags 2>/dev/null || echo dev)

.PHONY: proto-gen
proto-gen:
	protoc --proto_path=. --go_out=. --go-grpc_out=. pkg/proto/*.proto

.PHONY: build
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o $(BIN_DIR)/containerd-shim-hypercore-example ./cmd/containerd-shim-hypercore-example
	ln -sf containerd-shim-hypercore-example $(BIN_DIR)/hypercore

.PHONY: snapshot-helper
snapshot-helper:
	CGO_ENABLED=0 go build -trimpath -o $(BIN_DIR)/hypercore-restore-init ./cmd/hypercore-restore-init

.PHONY: clean
clean:
	rm -rf $(BIN_DIR)

.PHONY: fmt
fmt:
	go fmt ./...

.PHONY: lint
lint:
	golangci-lint run

.PHONY: lint-fix
lint-fix:
	golangci-lint run --fix


# Set BASE to the locally fetched target branch for the proposed push.
BASE ?= origin/main
.PHONY: test-python
test-python:
	@set -e; for suite in tests/*/; do \
		python3 -B -m unittest discover -s "$$suite" -p 'test_*.py'; \
	done

.PHONY: prepush
prepush:
	@test -z "$$(git status --porcelain)" || { echo "Commit or set aside pending changes to check the exact outgoing tree."; exit 1; }
	python3 scripts/check-publication.py "$(BASE)" HEAD
	go mod verify
	go vet ./...
	go test -race ./...
	$(MAKE) test-python build snapshot-helper
