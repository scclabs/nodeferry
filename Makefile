# nodeferry 构建与质量门禁
#
# 常用：
#   make build          本机构建到 bin/nodeferry
#   make build-linux    交叉编译 linux/amd64 与 arm64（部署到控制面）
#   make ci             格式检查 + vet + 单测(-race) + 文档一致性 + 构建（CI 与本地同一套）
#   make vuln           运行 govulncheck 扫描可达漏洞（需联网查询 Go 漏洞库，CI 独立门禁）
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
		echo "cannot read version: the repo root must contain a VERSION file with x.y.z (e.g. 0.2.0)" >&2; exit 1; fi
	@if ! printf '%s' "$(VERSION)" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$$'; then \
		echo "version must be three numeric parts x.y.z (no v prefix), currently \"$(VERSION)\"" >&2; exit 1; fi

.PHONY: version
version: verify-version ## print the current version (x.y.z)
	@echo "$(VERSION)"

.PHONY: tag
tag: verify-version ## create an annotated tag for the current commit (for releases; does not push)
	@if git rev-parse -q --verify "refs/tags/v$(VERSION)" >/dev/null; then \
		echo "tag v$(VERSION) already exists; no changes made" >&2; exit 1; fi
	@# 只允许给"发版提交"打标签：CHANGELOG 顶部必须已经出现 [$(VERSION)] 发布标题。
	@# 否则标签指向的提交里还写着 [Unreleased]，而且从它构建出的二进制报的版本号
	@# 会与 tag 对不上——那正是这套版本规则要防的事。
	@if ! grep -Eq '^## \[$(VERSION)\]' CHANGELOG.md; then \
		echo "CHANGELOG has no [$(VERSION)] release heading; cannot tag v$(VERSION)" >&2; \
		echo "first make the release commit: rename [Unreleased] to [$(VERSION)] - <date> and open a new empty [Unreleased] section" >&2; \
		exit 1; fi
	git tag -a "v$(VERSION)" -m "nodeferry v$(VERSION)"
	@echo "tagged v$(VERSION); push with: git push origin v$(VERSION)"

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
		echo "toolchain check failed: cannot read the version or GOROOT of $(GO)" >&2; exit 1; fi; \
	tv=$$(head -1 "$${root}/VERSION" 2>/dev/null); \
	if [ -n "$${tv}" ] && [ "$${tv}" != "$${gov}" ]; then \
		echo "toolchain check failed: go is [$${gov}], but the GOROOT it uses, $${root}, is [$${tv}] (two Go installs mixed)" >&2; \
		echo "  fix 1: unset GOROOT (recommended; to make it permanent, remove the export GOROOT line from your shell config)" >&2; \
		echo "  fix 2: make GOROOT match go: run ls -l \$$(command -v go) to see which install it belongs to, then point GOROOT at that tree's root" >&2; \
		exit 1; fi

.PHONY: build
build: verify-version verify-toolchain ## build the native binary
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/nodeferry
.PHONY: build-linux
build-linux: build-linux-amd64 build-linux-arm64 ## cross-compile linux/amd64 and arm64

.PHONY: build-linux-amd64
build-linux-amd64: verify-version verify-toolchain ## cross-compile linux/amd64 (release artifact, used by the release workflow)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-linux-amd64 ./cmd/nodeferry

.PHONY: build-linux-arm64
build-linux-arm64: verify-version verify-toolchain ## cross-compile linux/arm64
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-linux-arm64 ./cmd/nodeferry

.PHONY: test
test: ## unit tests
	$(GO) test ./...

.PHONY: test-race
test-race: ## unit tests (race detector)
	$(GO) test -race -count=1 ./...

.PHONY: vet
vet: ## go vet
	$(GO) vet ./...

.PHONY: fmt
fmt: ## format
	$(GOFMT) -w cmd internal tools

.PHONY: fmt-check
fmt-check: ## check formatting (fails on any diff)
	@out=$$($(GOFMT) -l cmd internal tools); if [ -n "$$out" ]; then echo "the following files are not formatted:"; echo "$$out"; exit 1; fi

# proto 代码生成。
#
# proto/nodeferry/v1/*.proto 是线格式的唯一事实源，生成物（internal/wire/*.pb.go）入库——
# 因此 CI 不需要 protoc（见 docs/archive/plans/dev-plan-by-boundary.md §7：契约测试跑在生成物上）。
# 插件版本与运行时的 protobuf/grpc 版本对齐；make proto-tools 装到当前 GOPATH/bin，
# 受限环境下 source ./.goenv 后即落在 .cache/gopath/bin（.cache 已被 .gitignore 忽略）。
PROTOC ?= protoc
PROTOC_GEN_GO_VERSION ?= v1.36.10
PROTOC_GEN_GO_GRPC_VERSION ?= v1.5.1
PROTO_PLUGIN_DIR ?= $(shell $(GO) env GOPATH)/bin

.PHONY: proto-tools
proto-tools: ## install the plugins needed to generate proto code (versions pinned here)
	$(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	$(GO) install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)

.PHONY: proto-check
proto-check: ## fail unless the installed protoc plugins match the pinned versions (generated code depends on them)
	@test -x "$(PROTO_PLUGIN_DIR)/protoc-gen-go" || { echo "missing $(PROTO_PLUGIN_DIR)/protoc-gen-go: run make proto-tools first" >&2; exit 1; }
	@test -x "$(PROTO_PLUGIN_DIR)/protoc-gen-go-grpc" || { echo "missing $(PROTO_PLUGIN_DIR)/protoc-gen-go-grpc: run make proto-tools first" >&2; exit 1; }
	@got=$$($(PROTO_PLUGIN_DIR)/protoc-gen-go --version | awk '{print $$2}'); \
		want=$(PROTOC_GEN_GO_VERSION); \
		[ "$$got" = "$$want" ] || { echo "protoc-gen-go is $$got, want $$want: run make proto-tools" >&2; exit 1; }
	@got=$$($(PROTO_PLUGIN_DIR)/protoc-gen-go-grpc --version | awk '{print $$2}'); \
		want=$(PROTOC_GEN_GO_GRPC_VERSION); \
		[ "v$$got" = "$$want" ] || [ "$$got" = "$$want" ] || { echo "protoc-gen-go-grpc is $$got, want $$want: run make proto-tools" >&2; exit 1; }

.PHONY: proto
proto: proto-check ## generate Go code under internal/wire from proto/ (generated files are committed; commit them with proto changes)
	@command -v $(PROTOC) >/dev/null 2>&1 || { \
		echo "cannot find $(PROTOC): it is only needed when changing proto (this project uses 24.x); generated code is committed, so building/testing does not require it" >&2; exit 1; }
	$(PROTOC) --proto_path=proto \
		--plugin=protoc-gen-go=$(PROTO_PLUGIN_DIR)/protoc-gen-go \
		--plugin=protoc-gen-go-grpc=$(PROTO_PLUGIN_DIR)/protoc-gen-go-grpc \
		--go_out=. --go_opt=module=$(PKG) \
		--go-grpc_out=. --go-grpc_opt=module=$(PKG) \
		proto/nodeferry/v1/*.proto
	@echo "generated internal/wire from proto/; commit the generated files together with the proto changes"

.PHONY: proto-drift
proto-drift: proto-check ## fail if internal/wire differs from a fresh generation (committed generated code must match proto/)
	@tmp=$$(mktemp -d); \
	$(PROTOC) --proto_path=proto \
		--plugin=protoc-gen-go=$(PROTO_PLUGIN_DIR)/protoc-gen-go \
		--plugin=protoc-gen-go-grpc=$(PROTO_PLUGIN_DIR)/protoc-gen-go-grpc \
		--go_out=$$tmp --go_opt=module=$(PKG) \
		--go-grpc_out=$$tmp --go-grpc_opt=module=$(PKG) \
		proto/nodeferry/v1/*.proto || { rm -rf $$tmp; exit 1; }; \
	if ! diff -r $$tmp/internal/wire internal/wire >/dev/null; then \
		echo "internal/wire is out of date with proto/: run make proto and commit the result" >&2; \
		diff -r $$tmp/internal/wire internal/wire | head -40 >&2; rm -rf $$tmp; exit 1; fi; \
	rm -rf $$tmp; echo "proto-drift: internal/wire matches proto/"

.PHONY: docs-check
docs-check: ## consistency checks (reachable links / table columns / report fields / header badges / ledger column contract)
	$(GO) run ./tools/docscheck

# README 页头那三个徽章是**静态**的：私有仓库里 shields 的 github/* 动态徽章取不到数据，
# 页面上只会渲染成红色的 repo not found，所以值直接写在 URL 里——也就不会自己更新。
# 改完 VERSION / go.mod 跑一次这里；漏跑不会静默：docs-check（已并入 make ci）会拦下不一致。
.PHONY: badges
badges: verify-version ## rewrite the static README header badges from VERSION / go.mod
	@set -e; \
	tmp="$$(mktemp)"; trap 'rm -f "$$tmp"' EXIT; \
	awk -v ver="v$(VERSION)" -v gover="$(GOVER)" '{ if (sub(/badge\/版本-v[0-9]+\.[0-9]+\.[0-9]+-/, "badge/版本-" ver "-")) nv++; if (sub(/badge\/Go-[0-9][0-9.]*-/, "badge/Go-" gover "-")) ng++; print } END { if (nv == 0 || ng == 0) { print "README 页头里找不到版本号徽章或 Go 徽章（期望出现 badge/版本-v… 与 badge/Go-… 两段）：没有可重写的位置" > "/dev/stderr"; exit 1 } }' README.md > "$$tmp"; \
	if cmp -s README.md "$$tmp"; then echo "README header badges are already up to date: v$(VERSION) / Go $(GOVER)"; \
	else mv "$$tmp" README.md; echo "rewrote README header badges: v$(VERSION) / Go $(GOVER)"; fi

.PHONY: ci
# 启用仓库自带的提交信息钩子（.githooks/）；make ci 会自动执行。
.PHONY: hooks
hooks: ## enable the repo commit-msg hook (.githooks/); make ci runs this automatically
	@git config core.hooksPath .githooks

.PHONY: ci
ci: hooks verify-version fmt-check vet test-race docs-check build ## run CI locally
	@echo "CI passed: $(VERSION) ($(COMMIT))"

.PHONY: vuln
vuln: verify-toolchain ## scan reachable vulnerabilities via govulncheck (requires network)
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...

.PHONY: install
install: build ## install to /root/.nodeferry/bin (project convention: everything lives under that directory)
	install -d /root/.nodeferry/bin
	install -m 0755 $(BIN) /root/.nodeferry/bin/nodeferry

.PHONY: clean
clean: ## remove build artifacts
	$(RM) -r -- bin dist

.PHONY: probe
probe: ## read-only view of one node's current state (NODE=<ip|name> FROM=<source cluster> TO=<target cluster>; goes through the hub submit surface)
	@test -n "$(NODE)" && test -n "$(FROM)" && test -n "$(TO)" || { echo "usage: make probe NODE=<ip|name> FROM=<source cluster> TO=<target cluster>"; exit 2; }
	$(BIN) hub dispatch --node $(NODE) --action facts --from $(FROM) --to $(TO) --wait
