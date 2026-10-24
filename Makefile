# nodeferry 构建与质量门禁
#
# 常用：
#   make build          本机构建到 bin/nodeferry
#   make build-linux    交叉编译 linux/amd64 与 arm64（部署到控制面）
#   make ci             格式检查 + vet + 单测(-race) + 构建（CI 与本地同一套）
#   make install        安装到 /usr/local/bin
SHELL := /bin/bash
BIN   := bin/nodeferry
PKG   := github.com/scclabs/nodeferry

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X $(PKG)/internal/cli.Version=$(VERSION) \
	-X $(PKG)/internal/cli.Commit=$(COMMIT) \
	-X $(PKG)/internal/cli.Date=$(DATE)

GO ?= go
GOFMT ?= gofmt

.PHONY: help
help:
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

.PHONY: build
build: ## 构建本机二进制
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/nodeferry

.PHONY: build-linux
build-linux: ## 交叉编译 linux/amd64 与 arm64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-linux-amd64 ./cmd/nodeferry
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-linux-arm64 ./cmd/nodeferry

.PHONY: test
test: ## 单元测试
	$(GO) test ./...

.PHONY: test-race
test-race: ## 单元测试（竞态检测）
	$(GO) test -race -count=1 ./...

.PHONY: vet
vet: ## go vet
	$(GO) vet ./...

.PHONY: fmt
fmt: ## 格式化
	$(GOFMT) -w cmd internal

.PHONY: fmt-check
fmt-check: ## 检查格式（有差异即失败）
	@out=$$($(GOFMT) -l cmd internal); if [ -n "$$out" ]; then echo "以下文件未格式化:"; echo "$$out"; exit 1; fi

.PHONY: ci
ci: fmt-check vet test-race build ## 本地即 CI
	@echo "CI 通过：$(VERSION) ($(COMMIT))"

.PHONY: install
install: build ## 安装到 /usr/local/bin
	install -m 0755 $(BIN) /usr/local/bin/nodeferry

.PHONY: clean
clean: ## 清理构建产物
	$(RM) -r -- bin dist

.PHONY: probe
probe: ## 用真实集群做只读巡检（需先 ssh scan 记录主机密钥）
	$(BIN) audit --config examples/nodeferry.yaml
