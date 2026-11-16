#!/bin/sh
# nodeferry 安装脚本：只有 install / update / uninstall 三个动作，没有其他选项。
#
#   sh install.sh install      安装（已安装则提示改用 update，不静默覆盖）
#   sh install.sh update       更新（未安装则提示改用 install；旧二进制备份为 nodeferry.bak）
#   sh install.sh uninstall    卸载（连同备份一起删除；没装过也不报错）
#   sh install.sh -h           显示帮助
#
# 产物从哪来：**脚本自己所在目录**里的 nodeferry-linux-amd64（找不到就退而取 nodeferry）。
#   同名 .sha256 文件存在就校验，不存在则打印警告后继续。
#   故意不做"联网下载"：GitHub Release 资产的下载域名在实验网里不可达，而这条路也无法在
#   本地被真实验证。要装新版本，就把产物与本脚本放在一起。
#
# 装到哪：默认 /root/.nodeferry/bin/nodeferry。项目约定所有相关内容都收在这一个目录下
#   （nodeferry.yaml、nodes.txt、lock、logs/、脚本与二进制同处 /root/.nodeferry/）。
#   注意它**不在 PATH 上**——调用一律走绝对路径，cron 与 tick 脚本都是这么写的。
#   要装到别处（例如临时目录做验证）用环境变量，不需要命令行参数：
#     NODEFERRY_BIN_DIR=/tmp/nf-verify/bin sh install.sh install
#
# 退出码：0 成功 ｜ 1 校验或安装失败 ｜ 2 用法错误、权限不足或状态不匹配
#
# 边界：只动 /root/.nodeferry/bin 下的这一个文件（及其 .bak）。不碰集群、不装 kubectl、
# 不配 SSH 互信、不写 systemd、不改 crontab，也不碰同目录的 nodeferry.yaml 与 logs/。
set -u
LC_ALL=C
export LC_ALL

PROG=${0##*/}
BIN_DIR=${NODEFERRY_BIN_DIR:-/root/.nodeferry/bin}
BIN=$BIN_DIR/nodeferry
BAK=$BIN_DIR/nodeferry.bak
SRC_DIR=$(dirname "$0")
TMPF=""

usage() {
	cat <<EOF
$PROG — nodeferry install script (three actions, no other options)

usage: sh $PROG <install|update|uninstall>

  install     Install. If the target already exists it is not overwritten; use update instead.
  update      Update. If the target does not exist, use install instead; the old binary is backed up as nodeferry.bak before replacement.
  uninstall   Remove the binary and backup; exits 0 even if nothing was installed.

target path: $BIN
           By project convention everything lives under /root/.nodeferry/; this location is **not on PATH**,
           so call it by absolute path. For a temporary test in another directory, use NODEFERRY_BIN_DIR=/tmp/nf/bin.
artifact: uses nodeferry-linux-amd64 or nodeferry from the script's directory; a same-named .sha256 is verified if present.

exit codes: 0 success | 1 verification or install failure | 2 usage error, insufficient permission, or state mismatch
EOF
}

note() { printf '%s: %s\n' "$PROG" "$1"; }
warn() { printf '%s: warning: %s\n' "$PROG" "$1" >&2; }
fail() { printf '%s: error: %s\n' "$PROG" "$1" >&2; exit 1; }
baduse() { printf '%s: error: %s\n' "$PROG" "$1" >&2; exit 2; }

cleanup() { [ -n "$TMPF" ] && rm -f "$TMPF"; return 0; }
trap cleanup EXIT INT TERM

# ── 小工具 ──────────────────────────────────────────────────────────────

# 计算文件的 sha256（sha256sum 或 macOS 的 shasum，二者取其一）
sha_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1; exit}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | awk '{print $1; exit}'
	else
		return 1
	fi
}

# 已安装二进制的自报版本号（`nodeferry version` 第一行第二列）
version_of() {
	[ -x "$1" ] || return 1
	"$1" version 2>/dev/null | awk 'NR == 1 {print $2; exit}'
}

# 找产物：名字顺序是 nodeferry-linux-amd64 → nodeferry（脚本所在目录优先于当前目录），
# 但两份都在时优先"本机能跑起来"的那一份——开发机上常常同时存着 linux 产物与本机产物，
# 只按名字取会误报架构不符。
find_src() {
	for d in "$SRC_DIR" .; do
		for n in nodeferry-linux-amd64 nodeferry; do
			if [ -f "$d/$n" ] && [ -n "$(version_of "$d/$n")" ]; then
				printf '%s\n' "$d/$n"
				return 0
			fi
		done
	done
	# 都跑不起来（多半是架构不符）：返回第一个存在的，让调用方把原因报出来
	for d in "$SRC_DIR" .; do
		for n in nodeferry-linux-amd64 nodeferry; do
			if [ -f "$d/$n" ]; then
				printf '%s\n' "$d/$n"
				return 0
			fi
		done
	done
	return 1
}

# 校验产物：有 .sha256 就比对，没有只警告
verify_src() {
	src=$1
	if [ -f "$src.sha256" ]; then
		want=$(awk '{print $1; exit}' "$src.sha256")
		got=$(sha_of "$src") || fail "no sha256sum/shasum on this machine, cannot verify; check the artifact yourself first"
		if [ "$want" != "$got" ]; then
			fail "sha256 mismatch, refusing to install
  expected $want
  actual   $got
  file     $src"
		fi
		note "sha256 verified: $got"
	else
		warn "no $src.sha256, skipping verification (make sure the artifact source is trusted)"
	fi
}

# 检查目标目录可写（非 root 且不可写就直接说清楚，不静默提权）
check_writable() {
	if [ ! -d "$BIN_DIR" ]; then
		mkdir -p "$BIN_DIR" 2>/dev/null || baduse "directory does not exist and could not be created: $BIN_DIR (run as root, or set NODEFERRY_BIN_DIR to a writable directory)"
	fi
	[ -w "$BIN_DIR" ] || baduse "no write permission: $BIN_DIR (run as root, or set NODEFERRY_BIN_DIR to a writable directory)"
}

# 原子落盘：同目录写临时文件 → 装好权限 → rename 覆盖，PATH 上不会出现半个文件
put_binary() {
	src=$1
	TMPF=$(mktemp "$BIN_DIR/.nodeferry.XXXXXX") || fail "cannot create a temporary file in $BIN_DIR"
	cat "$src" >"$TMPF" || fail "failed to write temporary file: $TMPF"
	chmod 0755 "$TMPF" || fail "chmod failed: $TMPF"

	# 平台判据就是"能不能跑起来"：架构不符的二进制在这里直接失败，不留残余
	newver=$(version_of "$TMPF") || true
	if [ -z "${newver:-}" ]; then
		fail "artifact cannot run on this machine or report its version (architecture mismatch?): $src"
	fi

	if [ -f "$BIN" ]; then
		cp -p "$BIN" "$BAK" || fail "failed to back up the old binary: $BAK"
		oldver=$(version_of "$BAK") || oldver="unknown"
		mv -f "$TMPF" "$BIN" || fail "replace failed: $BIN"
		TMPF=""
		note "updated: $oldver → $newver (old version backed up to $BAK)"
	else
		mv -f "$TMPF" "$BIN" || fail "install failed: $BIN"
		TMPF=""
		note "installed: $newver → $BIN"
	fi

	# 收尾自检：直接跑刚落地的那一个文件
	got=$(version_of "$BIN") || fail "installed but cannot execute: $BIN"
	note "self-check passed: $BIN version → $got"
}

# ── 三个动作 ────────────────────────────────────────────────────────────

do_install() {
	if [ -f "$BIN" ]; then
		cur=$(version_of "$BIN") || cur="unknown"
		baduse "already installed (version $cur): $BIN
  to replace it use update; to remove it first use uninstall"
	fi
	src=$(find_src) || baduse "artifact not found: put nodeferry-linux-amd64 (or nodeferry) under $SRC_DIR and run again"
	check_writable
	verify_src "$src"
	put_binary "$src"
}

do_update() {
	if [ ! -f "$BIN" ]; then
		baduse "not installed: $BIN
  to install first, use install"
	fi
	src=$(find_src) || baduse "artifact not found: put the new nodeferry-linux-amd64 (or nodeferry) under $SRC_DIR and run again"
	check_writable
	verify_src "$src"
	put_binary "$src"
}

do_uninstall() {
	found=0
	if [ -f "$BIN" ]; then
		cur=$(version_of "$BIN") || cur="unknown"
		rm -f "$BIN" || fail "remove failed: $BIN"
		note "uninstalled: $BIN (version $cur)"
		found=1
	fi
	if [ -f "$BAK" ]; then
		rm -f "$BAK" || fail "remove failed: $BAK"
		note "removed backup: $BAK"
		found=1
	fi
	[ "$found" = 1 ] || note "not installed ($BIN does not exist), nothing to uninstall"
}

# ── 入口 ────────────────────────────────────────────────────────────────

case "${1:-}" in
	install)   do_install ;;
	update)    do_update ;;
	uninstall) do_uninstall ;;
	-h|--help|help) usage ;;
	"")        usage >&2; baduse "missing action: need install, update or uninstall" ;;
	*)         usage >&2; baduse "unknown action: $1 (only install, update, uninstall are accepted)" ;;
esac
