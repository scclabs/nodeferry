#!/bin/sh
# nodeferry agent 管理脚本（在**节点上**运行）。doctor 是重点：它把 deploy/README.md 里那份
# 目录规范变成可执行的体检，一眼看出"这个节点还差什么"。
#
#   sh agent-ctl.sh status        服务与关键文件一屏看完（只读）
#   sh agent-ctl.sh doctor        目录规范逐项 + 配置校验 + 接入自检（只读；有 FAIL 退 1）
#   sh agent-ctl.sh start|stop|restart
#   sh agent-ctl.sh logs [行数]   最近日志（默认 50 行；跟读用 journalctl -u <单元> -f）
#   sh agent-ctl.sh version       二进制与已安装单元的自报
#   sh agent-ctl.sh uninstall     转交 agent-install.sh uninstall（数据默认保留）
#   sh agent-ctl.sh -h            帮助
#
# 只读动作（status / doctor / logs / version）不需要 root；起停服务与卸载需要。
#
# 环境变量：NODEFERRY_ROOT（默认 /root/.nodeferry）、NODEFERRY_SYSTEMD_DIR、
#   NODEFERRY_SKIP_SELFCHECK=1（doctor 跳过 agent run --once）、
#   NODEFERRY_SKIP_SYSTEMCTL=1（没有 systemd 的环境：只做文件与配置层面的检查）
#
# 退出码：0 一切正常 ｜ 1 体检有 FAIL 或动作失败 ｜ 2 用法错误、权限不足
set -u
LC_ALL=C
export LC_ALL

PROG=${0##*/}
ROOT=${NODEFERRY_ROOT:-/root/.nodeferry}
SYSTEMD_DIR=${NODEFERRY_SYSTEMD_DIR:-/etc/systemd/system}
UNIT_NAME=nodeferry-agent.service
UNIT_DST=$SYSTEMD_DIR/$UNIT_NAME
BIN=$ROOT/bin/nodeferry
HOMEDIR_REQUIRED=$(dirname "$ROOT")
SRC_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
FAILED=0
WARNED=0

usage() {
	cat <<EOF
$PROG — nodeferry agent 管理脚本

用法: sh $PROG <status|doctor|start|stop|restart|logs [行数]|version|uninstall>

项目根: $ROOT
单元: $UNIT_DST

doctor 查什么（全部只读）：
  * 目录规范：bin pki state tools tools/logs logs 的存在性与权限（对照 deploy/README.md）
  * 关键文件：agent.yaml / enroll.yaml 是否在位、权限是否 0600
  * 配置：nodeferry config check --role agent
  * 接入：agent run --once（能连上 hub 即通过；NODEFERRY_SKIP_SELFCHECK=1 跳过）
  * systemd：单元文件在不在、服务 active 不 active

退出码: 0 一切正常 ｜ 1 体检有 FAIL 或动作失败 ｜ 2 用法错误、权限不足
EOF
}

note() { printf '%s: %s\n' "$PROG" "$1"; }
fail() { printf '%s: 错误: %s\n' "$PROG" "$1" >&2; exit 1; }
baduse() { printf '%s: 错误: %s\n' "$PROG" "$1" >&2; exit 2; }

ok() { printf '  [ OK ] %s\n' "$1"; }
bad() { printf '  [FAIL] %s\n' "$1"; FAILED=$((FAILED + 1)); }
soft() { printf '  [WARN] %s\n' "$1"; WARNED=$((WARNED + 1)); }
skip() { printf '  [SKIP] %s\n' "$1"; }

have_systemctl() {
	[ "${NODEFERRY_SKIP_SYSTEMCTL:-}" = 1 ] && return 1
	command -v systemctl >/dev/null 2>&1
}

need_root() {
	[ "$(id -u)" = 0 ] || baduse "这个动作需要 root（改 systemd 服务状态）；看状态用 status / doctor"
}

# 权限取 '' 到 '7777' 之间的三位或四位八进制。GNU stat 与 BSD stat 的参数不同，两个都试。
mode_of() {
	if stat -c %a "$1" >/dev/null 2>&1; then
		stat -c %a "$1"
	else
		stat -f %Lp "$1" 2>/dev/null
	fi
}

# 目录规范一条：缺了是 FAIL（agent 起不来或会以别的权限自行创建），权限不符是 WARN。
check_dir() { # check_dir <目录> <期望权限> <用途>
	if [ ! -d "$1" ]; then
		bad "$1 不存在：$3——跑一次 agent-install.sh layout 建齐"
		return
	fi
	m=$(mode_of "$1")
	if [ "$m" = "$2" ]; then
		ok "$1  $m  $3"
	else
		soft "$1 权限 $m（规范 $2）$3"
	fi
}

check_file() { # check_file <文件> <期望权限> <是否必须> <用途>
	if [ ! -f "$1" ]; then
		if [ "$3" = must ]; then bad "$1 不存在：$4"; else soft "$1 不存在：$4"; fi
		return
	fi
	m=$(mode_of "$1")
	if [ "$m" = "$2" ]; then
		ok "$1  $m  $4"
	else
		soft "$1 权限 $m（规范 $2）——$4"
	fi
}

# ── 动作 ────────────────────────────────────────────────────────────────

do_status() {
	printf '项目根: %s\n' "$ROOT"
	printf '单元:   %s\n' "$UNIT_DST"
	if have_systemctl; then
		active=$(systemctl is-active "$UNIT_NAME" 2>/dev/null || true)
		enabled=$(systemctl is-enabled "$UNIT_NAME" 2>/dev/null || true)
		printf '服务:   %s（%s）\n' "${active:-未知}" "${enabled:-未知}"
	else
		printf '服务:   未知（未找到 systemd 或 NODEFERRY_SKIP_SYSTEMCTL=1）\n'
	fi
	if [ -x "$BIN" ]; then
		printf '二进制: %s\n' "$("$BIN" version 2>/dev/null | head -1)"
	else
		printf '二进制: 缺失（%s）\n' "$BIN"
	fi
	for f in "$ROOT/agent.yaml" "$ROOT/enroll.yaml" "$ROOT/pki/agent.crt" "$ROOT/pki/hub-ca.crt"; do
		if [ -e "$f" ]; then
			printf '  %-32s %s\n' "$f" "$(mode_of "$f")"
		else
			printf '  %-32s 缺失\n' "$f"
		fi
	done
	printf '在线视图（在**执行机**上跑）：nodeferry status —— 这里只能看到本机文件与服务\n'
}

do_doctor() {
	printf '== 目录规范（%s）==\n' "$ROOT"
	check_dir "$ROOT" 700 "项目根"
	check_dir "$ROOT/bin" 755 "二进制"
	check_dir "$ROOT/pki" 700 "证书与信任锚"
	check_dir "$ROOT/state" 700 "进度账"
	check_dir "$ROOT/tools" 700 "节点工作目录"
	check_dir "$ROOT/tools/logs" 700 "join 日志（含明文 token）"
	check_dir "$ROOT/logs" 700 "运维导出"

	printf '== 关键文件 ==\n'
	check_file "$ROOT/agent.yaml" 600 must "agent 配置"
	# 一次性凭据被消费掉之后删不删都不算问题：已入网（pki/agent.crt 在）就不该再为它报 WARN。
	if [ -f "$ROOT/enroll.yaml" ]; then
		check_file "$ROOT/enroll.yaml" 600 opt "一次性入网凭据（已入网，可删）"
	elif [ -f "$ROOT/pki/agent.crt" ]; then
		ok "$ROOT/enroll.yaml 已清理（已入网，一次性凭据不再需要）"
	else
		soft "$ROOT/enroll.yaml 不存在：一次性入网凭据（入网成功后即失效，可以删）"
	fi
	check_file "$ROOT/pki/hub-ca.crt" 644 opt "hub CA 信任锚（首次入网时写入）"
	check_file "$ROOT/pki/agent.crt" 644 opt "agent 客户端证书（入网后写入）"
	check_file "$ROOT/pki/agent.key" 600 opt "agent 私钥"

	printf '== 配置 ==\n'
	if [ -x "$BIN" ]; then
		if ( cd / && HOME="$HOMEDIR_REQUIRED" "$BIN" config check --role agent >/dev/null 2>&1 ); then
			ok "nodeferry config check --role agent"
		else
			bad "nodeferry config check --role agent 不通过："
			( cd / && HOME="$HOMEDIR_REQUIRED" "$BIN" config check --role agent 2>&1 | sed 's/^/         /' ) || true
		fi
	else
		bad "$BIN 不存在或不可执行——先跑 agent-install.sh install"
	fi

	printf '== 接入 ==\n'
	if [ "${NODEFERRY_SKIP_SELFCHECK:-}" = 1 ]; then
		skip "agent run --once（NODEFERRY_SKIP_SELFCHECK=1）"
	elif [ -x "$BIN" ]; then
		if ( cd / && HOME="$HOMEDIR_REQUIRED" "$BIN" agent run --once >/dev/null 2>&1 ); then
			ok "agent run --once：能连上 hub"
		else
			bad "agent run --once 失败（hub 不可达 / 凭据已失效）："
			( cd / && HOME="$HOMEDIR_REQUIRED" "$BIN" agent run --once 2>&1 | sed 's/^/         /' ) || true
		fi
	else
		skip "agent run --once（二进制缺失）"
	fi

	printf '== systemd ==\n'
	if [ -f "$UNIT_DST" ]; then
		ok "单元在位：$UNIT_DST"
	else
		bad "单元缺失：$UNIT_DST（跑 agent-install.sh install）"
	fi
	if have_systemctl; then
		active=$(systemctl is-active "$UNIT_NAME" 2>/dev/null || true)
		if [ "$active" = active ]; then
			ok "服务 active"
		else
			bad "服务不是 active（$active）：journalctl -u $UNIT_NAME -n 50"
		fi
	else
		skip "systemctl（未找到 systemd 或 NODEFERRY_SKIP_SYSTEMCTL=1）"
	fi

	printf '\n体检结果：FAIL %d 项，WARN %d 项\n' "$FAILED" "$WARNED"
	[ "$FAILED" = 0 ] || exit 1
	note "全过"
}

do_systemctl() { # do_systemctl <start|stop|restart>
	need_root
	have_systemctl || baduse "没找到 systemctl（或用 NODEFERRY_SKIP_SYSTEMCTL=1 跳过了）：这个环境没有 systemd"
	systemctl "$1" "$UNIT_NAME" || fail "systemctl $1 $UNIT_NAME 失败"
	sleep 1
	printf '  %s → %s\n' "$UNIT_NAME" "$(systemctl is-active "$UNIT_NAME" 2>/dev/null || echo 未知)"
}

do_logs() {
	lines=${1:-50}
	case "$lines" in
		''|*[!0-9]*) baduse "行数必须是数字，例如：sh $PROG logs 200" ;;
	esac
	have_systemctl || baduse "没找到 journalctl/systemd：这个环境没有 systemd，日志看不了"
	journalctl -u "$UNIT_NAME" --no-pager -n "$lines" || fail "journalctl 读取失败"
	printf '\n跟读：journalctl -u %s -f\n' "$UNIT_NAME"
}

do_version() {
	if [ -x "$BIN" ]; then
		"$BIN" version || fail "运行 $BIN version 失败"
	else
		baduse "二进制不存在: $BIN"
	fi
	if [ -f "$UNIT_DST" ]; then
		printf '\n已安装单元（%s）里的关键行：\n' "$UNIT_DST"
		grep -E '^(Environment|ExecStart|Restart|TimeoutStopSec|LimitNOFILE)=' "$UNIT_DST" | sed 's/^/  /'
	else
		printf '\n单元未安装：%s\n' "$UNIT_DST"
	fi
}

do_uninstall() {
	need_root
	sh_path=""
	for c in "$SRC_DIR/agent-install.sh" "$SRC_DIR/deploy/agent-install.sh"; do
		[ -f "$c" ] && { sh_path=$c; break; }
	done
	[ -n "$sh_path" ] || baduse "找不到 agent-install.sh（卸载逻辑在那边，避免两份实现）：把 deploy/ 一起带上"
	NODEFERRY_ROOT="$ROOT" NODEFERRY_SYSTEMD_DIR="$SYSTEMD_DIR" sh "$sh_path" uninstall
}

case "${1:-}" in
	status)    do_status ;;
	doctor)    do_doctor ;;
	start)     do_systemctl start ;;
	stop)      do_systemctl stop ;;
	restart)   do_systemctl restart ;;
	logs)      do_logs "${2:-50}" ;;
	version)   do_version ;;
	uninstall) do_uninstall ;;
	-h|--help|help) usage ;;
	"")        usage >&2; baduse "缺少动作：需要 status、doctor、start、stop、restart、logs、version 或 uninstall" ;;
	*)         usage >&2; baduse "未知动作: $1" ;;
esac
