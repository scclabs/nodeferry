# nodeferry 构建与质量门禁
#
# 常用：
#   make build          本机构建到 bin/nodeferry
#   make build-linux    交叉编译 linux/amd64 与 arm64（部署到控制面）
#   make ci             格式检查 + vet + 单测(-race) + 文档一致性 + 构建（CI 与本地同一套）
#   make docs-check     一致性：链接可达 / 表格列数 / 报告字段冻进契约 / 页头徽章 / 三份脚本的台账列相同
#   make proto          由 proto/ 生成 internal/wire 下的 Go 代码（只有改线格式时才需要；生成物入库）
#   make badges         按 VERSION 与 go.mod 重写 README 页头的静态徽章
#   make install        安装到 /root/.nodeferry/bin
#   make version        打印当前版本号（来源于仓库根的 VERSION 文件）
#   make tag            发版：给当前提交打 v<版本号> 标签（不自动推送）
SHELL := /bin/bash
BIN   := bin/nodeferry
PKG   := github.com/scclabs/nodeferry

# 版本号规范：只允许 x.y.z（三段数字），唯一事实源是仓库根的 VERSION 文件。
# v 前缀只属于 git tag（v0.2.0），不属于版本号本身；git 的 SHA / 构建时间走 Commit / Date 字段。
VERSION := $(shell cat VERSION 2>/dev/null)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
# Go 版本徽章的取值来源：go.mod 里的 go 指令（版本号的唯一事实源仍是 VERSION）。
GOVER   := $(shell awk '/^go /{print $$2; exit}' go.mod 2>/dev/null)
LDFLAGS := -s -w \
	-X $(PKG)/internal/version.Version=$(VERSION) \
	-X $(PKG)/internal/version.Commit=$(COMMIT) \
	-X $(PKG)/internal/version.Date=$(DATE)

GO ?= go
GOFMT ?= gofmt

.PHONY: help
help:
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

# 版本号校验：放在构建之前，格式不对直接失败。
# 失败关闭是故意的——曾经这里注入的是 `git describe` 的结果，于是 `nodeferry version`
# 会打印出 `a972f75-dirty`；那种串既不是版本号，也已经由 Commit 字段表达过了。
.PHONY: verify-version
verify-version:
	@if [ -z "$(VERSION)" ]; then \
		echo "读不到版本号：仓库根应有 VERSION 文件，内容为 x.y.z（例如 0.2.0）" >&2; exit 1; fi
	@if ! printf '%s' "$(VERSION)" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$$'; then \
		echo "版本号必须是 x.y.z 三段数字（不带 v 前缀），当前为 \"$(VERSION)\"" >&2; exit 1; fi

.PHONY: version
version: verify-version ## 打印当前版本号（x.y.z）
	@echo "$(VERSION)"

.PHONY: tag
tag: verify-version ## 给当前提交打注释标签（发版用，不自动推送）
	@if git rev-parse -q --verify "refs/tags/v$(VERSION)" >/dev/null; then \
		echo "标签 v$(VERSION) 已存在，未做任何改动" >&2; exit 1; fi
	@# 只允许给"发版提交"打标签：CHANGELOG 顶部必须已经出现 [$(VERSION)] 发布标题。
	@# 否则标签指向的提交里还写着 [Unreleased]，而且从它构建出的二进制报的版本号
	@# 会与 tag 对不上——那正是这套版本规则要防的事。
	@if ! grep -Eq '^## \[$(VERSION)\]' CHANGELOG.md; then \
		echo "CHANGELOG 里没有 [$(VERSION)] 发布标题，不能打标签 v$(VERSION)" >&2; \
		echo "请先做发版提交：把 [Unreleased] 改名为 [$(VERSION)] - <日期>，并新开一个空的 [Unreleased] 段" >&2; \
		exit 1; fi
	git tag -a "v$(VERSION)" -m "nodeferry v$(VERSION)"
	@echo "已打标签 v$(VERSION)；推送：git push origin v$(VERSION)"

# 工具链自检：`go` 与它实际使用的 GOROOT 必须来自同一套安装。
#
# 为什么要单独一道（真机上的报错原话）：官方 pkg 安装器会把 `export GOROOT="/usr/local/go"`
# 写进 shell 配置（那里可能是 Go 1.23 的树），而 PATH 里的 `go` 来自另一套（例如
# GOTOOLCHAIN 下载的 1.27.3）。此时构建会喷出上百行
#   compile: version "go1.23.0" does not match go tool version "go1.27.3"
#   asm: flag provided but not defined: -std
# 每一行都指向标准库，看上去像代码或依赖坏了，真因却是两套 Go 混用（编译器来自 GOROOT、
# 驱动是另一套，对比 `-goversion` 与 `runtime.Version()`）。这里把它变成一句能照做的话。
.PHONY: verify-toolchain
verify-toolchain:
	@gov=$$($(GO) version 2>/dev/null | awk '{print $$3}'); \
	root=$$($(GO) env GOROOT 2>/dev/null); \
	if [ -z "$${gov}" ] || [ -z "$${root}" ]; then \
		echo "工具链自检失败：读不到 $(GO) 的版本或 GOROOT" >&2; exit 1; fi; \
	tv=$$(head -1 "$${root}/VERSION" 2>/dev/null); \
	if [ -n "$${tv}" ] && [ "$${tv}" != "$${gov}" ]; then \
		echo "工具链自检失败：go 是 [$${gov}]，但它使用的 GOROOT=$${root} 是 [$${tv}]（两套 Go 混用）" >&2; \
		echo "  修法一：unset GOROOT（推荐；持久化请删掉 shell 配置里的 export GOROOT 那一行）" >&2; \
		echo "  修法二：让 GOROOT 与 go 同源：ls -l \$$(command -v go) 看它属于哪套安装，再指向同一棵树的根" >&2; \
		exit 1; fi

.PHONY: build
build: verify-version verify-toolchain ## 构建本机二进制
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/nodeferry
.PHONY: build-linux
build-linux: build-linux-amd64 build-linux-arm64 ## 交叉编译 linux/amd64 与 arm64

.PHONY: build-linux-amd64
build-linux-amd64: verify-version verify-toolchain ## 交叉编译 linux/amd64（发布产物，release 工作流用它）
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-linux-amd64 ./cmd/nodeferry

.PHONY: build-linux-arm64
build-linux-arm64: verify-version verify-toolchain ## 交叉编译 linux/arm64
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
	$(GOFMT) -w cmd internal tools

.PHONY: fmt-check
fmt-check: ## 检查格式（有差异即失败）
	@out=$$($(GOFMT) -l cmd internal tools); if [ -n "$$out" ]; then echo "以下文件未格式化:"; echo "$$out"; exit 1; fi

# proto 代码生成。
#
# proto/nodeferry/v1/*.proto 是线格式的唯一事实源，生成物（internal/wire/*.pb.go）入库——
# 因此 CI 不需要 protoc（见 docs/refactor/dev-plan-by-boundary.md §7：契约测试跑在生成物上）。
# 插件版本与运行时的 protobuf/grpc 版本对齐；make proto-tools 装到当前 GOPATH/bin，
# 受限环境下 source ./.goenv 后即落在 .cache/gopath/bin（.cache 已被 .gitignore 忽略）。
PROTOC ?= protoc
PROTOC_GEN_GO_VERSION ?= v1.36.10
PROTOC_GEN_GO_GRPC_VERSION ?= v1.5.1
PROTO_PLUGIN_DIR ?= $(shell $(GO) env GOPATH)/bin

.PHONY: proto-tools
proto-tools: ## 安装生成 proto 代码所需的插件（版本钉在这里）
	$(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	$(GO) install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)

.PHONY: proto
proto: ## 由 proto/ 生成 internal/wire 下的 Go 代码（生成物入库，改完请一并提交）
	@command -v $(PROTOC) >/dev/null 2>&1 || { \
		echo "找不到 $(PROTOC)：改 proto 才需要它（本项目用 24.x）；生成物已入库，只是构建/测试不必装" >&2; exit 1; }
	@test -x "$(PROTO_PLUGIN_DIR)/protoc-gen-go" || { echo "缺少 $(PROTO_PLUGIN_DIR)/protoc-gen-go：先跑 make proto-tools" >&2; exit 1; }
	@test -x "$(PROTO_PLUGIN_DIR)/protoc-gen-go-grpc" || { echo "缺少 $(PROTO_PLUGIN_DIR)/protoc-gen-go-grpc：先跑 make proto-tools" >&2; exit 1; }
	$(PROTOC) --proto_path=proto \
		--plugin=protoc-gen-go=$(PROTO_PLUGIN_DIR)/protoc-gen-go \
		--plugin=protoc-gen-go-grpc=$(PROTO_PLUGIN_DIR)/protoc-gen-go-grpc \
		--go_out=. --go_opt=module=$(PKG) \
		--go-grpc_out=. --go-grpc_opt=module=$(PKG) \
		proto/nodeferry/v1/*.proto
	@echo "已由 proto/ 生成 internal/wire；生成物请与 proto 改动一起提交"

.PHONY: docs-check
docs-check: ## 一致性（链接可达 / 表格列数 / 报告字段 / 页头徽章 / 台账列契约）
	$(GO) run ./tools/docscheck

# README 页头那三个徽章是**静态**的：私有仓库里 shields 的 github/* 动态徽章取不到数据，
# 页面上只会渲染成红色的 repo not found，所以值直接写在 URL 里——也就不会自己更新。
# 改完 VERSION / go.mod 跑一次这里；漏跑不会静默：docs-check（已并入 make ci）会拦下不一致。
.PHONY: badges
badges: verify-version ## 按 VERSION / go.mod 重写 README 页头的静态徽章
	@set -e; \
	tmp="$$(mktemp)"; trap 'rm -f "$$tmp"' EXIT; \
	awk -v ver="v$(VERSION)" -v gover="$(GOVER)" '{ if (sub(/badge\/版本-v[0-9]+\.[0-9]+\.[0-9]+-/, "badge/版本-" ver "-")) nv++; if (sub(/badge\/Go-[0-9][0-9.]*-/, "badge/Go-" gover "-")) ng++; print } END { if (nv == 0 || ng == 0) { print "README 页头里找不到版本号徽章或 Go 徽章（期望出现 badge/版本-v… 与 badge/Go-… 两段）：没有可重写的位置" > "/dev/stderr"; exit 1 } }' README.md > "$$tmp"; \
	if cmp -s README.md "$$tmp"; then echo "README 页头徽章已是最新：v$(VERSION) / Go $(GOVER)"; \
	else mv "$$tmp" README.md; echo "已重写 README 页头徽章：v$(VERSION) / Go $(GOVER)"; fi

.PHONY: ci
ci: verify-version fmt-check vet test-race docs-check build ## 本地即 CI
	@echo "CI 通过：$(VERSION) ($(COMMIT))"

.PHONY: install
install: build ## 安装到 /root/.nodeferry/bin（项目约定：所有相关内容都在该目录下）
	install -d /root/.nodeferry/bin
	install -m 0755 $(BIN) /root/.nodeferry/bin/nodeferry

.PHONY: clean
clean: ## 清理构建产物
	$(RM) -r -- bin dist

.PHONY: probe
probe: ## 只读查看单台节点现状（NODE=<ip|name> FROM=<源集群> TO=<目标集群>，走 hub 提交面）
	@test -n "$(NODE)" && test -n "$(FROM)" && test -n "$(TO)" || { echo "用法: make probe NODE=<ip|name> FROM=<源集群> TO=<目标集群>"; exit 2; }
	$(BIN) hub dispatch --node $(NODE) --action facts --from $(FROM) --to $(TO) --wait
