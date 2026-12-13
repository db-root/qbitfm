BINARY := qbitfm

# 版本号来源优先级：make VERSION=x.y.z > git describe > 兜底常量
# git describe 形如 v0.3.0 / v0.3.0-3-gabc1234 / v0.3.0-dirty，统一去掉前缀 v
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//')
ifeq ($(strip $(VERSION)),)
VERSION := 0.3.0
endif
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)

LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)

# release 目标的多平台矩阵（与 .github/workflows/release.yml 保持一致）
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64

.PHONY: build release run test fmt vet docker docker-runtime mock clean version

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) .

# 本机可复现的多平台产物：dist/qbitfm_<version>_<os>_<arch> + checksums.txt
release:
	rm -rf dist
	mkdir -p dist
	@set -e; for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=""; \
		if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		out="dist/$(BINARY)_$(VERSION)_$${os}_$${arch}$${ext}"; \
		echo "构建 $$out"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o "$$out" .; \
	done
	@cd dist && files=$$(ls -1 | grep -v '^checksums.txt$$') && \
		(sha256sum $$files > checksums.txt 2>/dev/null || shasum -a 256 $$files > checksums.txt)
	@echo "--- dist/checksums.txt ---"
	@cat dist/checksums.txt

# 配置只有一个来源：配置文件（不读环境变量）。
# 首次运行会生成 $(CONFIG)（0600）与同目录 token（0600）。
CONFIG ?= $(HOME)/.config/qbitfm/config.json

run: build
	./$(BINARY) -config $(CONFIG)

test:
	go test ./...

fmt:
	gofmt -w *.go

vet:
	go vet ./...

version:
	@echo $(VERSION)

docker:
	docker build --build-arg VERSION=$(VERSION) -t qbitfm:$(VERSION) .

docker-runtime: build
	docker build -f Dockerfile.runtime -t qbitfm:$(VERSION) .

mock:
	python3 mock/qbit_mock.py

clean:
	rm -f $(BINARY)
	rm -rf dist
