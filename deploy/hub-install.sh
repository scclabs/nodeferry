#!/bin/sh
# nodeferry hub 部署脚本（在**执行机**上以 root 运行）。四个动作，没有其他选项。
#
#   sh hub-install.sh layout     只按目录规范创建/修正在用到的目录
#   sh hub-install.sh install    首次部署：目录规范 + 二进制 + systemd 单元 + enable
#   sh hub-install.sh update     换二进制与单元并重启（nodeferry.yaml / pki / kubeconfig 不动）
#   sh hub-install.sh uninstall  停服务、禁用并删单元；数据与凭据一律保留
#   sh hub-install.sh -h         帮助
#
# 它**不碰集群登记**：nodeferry.yaml 由 `nodeferry config init <kubeconfig>` 生成（顺带把 kubeconfig
# 登记进 <根>/kubeconfig/<集群名>.conf），pki/ 由 `nodeferry ca init` 生成。两件事都需要人工
# 提供集群管理员凭据，脚本替不了，所以 install 只把"能启动的地基"铺好，并在结尾把顺序打出来。
# 二进制的安装规则复用仓库根的 install.sh（原子替换、sha256 校验、版本自检）。
#
# 环境变量（默认值即生产值）：
#   NODEFERRY_ROOT=/root/.nodeferry    项目根，**必须**是名为 .nodeferry 的目录
#   NODEFERRY_SYSTEMD_DIR=/etc/systemd/system
#   NODEFERRY_UNIT_SRC=<单元文件路径>   缺省在脚本同级的 systemd/ 或同级目录里找
#   NODEFERRY_BIN_SRC=<产物路径>       指定本地产物（连同可选的 .sha256）交给 install.sh
#   NODEFERRY_SKIP_SYSTEMCTL=1         不调用 systemctl（验证脚本、或没有 systemd 的环境）
#   NODEFERRY_ALLOW_NONROOT=1          非 root 也继续（只用于在临时目录里验证）
#
# 退出码：0 成功 ｜ 1 执行中失败 ｜ 2 用法错误、权限不足或状态不匹配
#
# 边界：不建集群、不签证书、不改 crontab、不装 kubectl。hub 本身**不需要 root**
# （配置校验拒绝特权端口），这里的 root 是 /root/.nodeferry 这个目录约定的要求。
set -u
LC_ALL=C
export LC_ALL

PROG=${0##*/}
ROOT=${NODEFERRY_ROOT:-/root/.nodeferry}
SYSTEMD_DIR=${NODEFERRY_SYSTEMD_DIR:-/etc/systemd/system}
UNIT_NAME=nodeferry-hub.service
UNIT_DST=$SYSTEMD_DIR/$UNIT_NAME
BIN=$ROOT/bin/nodeferry
SRC_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
HOMEDIR_REQUIRED=$(dirname "$ROOT")

usage() {
	cat <<EOF
$PROG — nodeferry hub 部署脚本（四个动作，无其他选项）

用法: sh $PROG <layout|install|update|uninstall>

  layout      只创建/修正目录规范（bin pki kubeconfig enroll-tokens logs），不动别的。
  install     首次部署：目录规范 → 二进制 → systemd 单元 → enable（配置就绪才启动）。
  update      更新二进制与单元并重启服务；nodeferry.yaml / pki / kubeconfig 不动。
  uninstall   停服务、禁用、删单元；nodeferry.yaml / pki / kubeconfig / enroll-tokens 一律保留。

项目根: $ROOT（**必须**叫 .nodeferry：二进制只按 \$HOME 找配置，没有第二个开关）
单元落点: $UNIT_DST

顺序（本脚本不代做，因为都要人工凭据）：
  1) nodeferry config init <kubeconfig>   生成 nodeferry.yaml 并登记 kubeconfig/<集群名>.conf
  2) nodeferry ca init                    生成 pki/ca.crt 与 pki/hub.crt
  3) 编辑 nodeferry.yaml 的 listen.address 为"节点能连到的那个 IP"
  4) 再跑本脚本 install（或在就绪后 systemctl start $UNIT_NAME）

退出码: 0 成功 ｜ 1 执行中失败 ｜ 2 用法错误/权限不足/状态不匹配
EOF
}

note() { printf '%s: %s\n' "$PROG" "$1"; }
warn() { printf '%s: 警告: %s\n' "$PROG" "$1" >&2; }
fail() { printf '%s: 错误: %s\n' "$PROG" "$1" >&2; exit 1; }
baduse() { printf '%s: 错误: %s\n' "$PROG" "$1" >&2; exit 2; }

check_root_shape() {
	case "$ROOT" in
		*/.nodeferry) : ;;
		*) baduse "项目根必须是 .nodeferry 目录（二进制按 \$HOME/.nodeferry 找配置），当前为 $ROOT" ;;
	esac
	case "$ROOT" in
		/*) : ;;
		*) baduse "项目根必须是绝对路径，当前为 $ROOT" ;;
	esac
	if [ "$(id -u)" != 0 ] && [ "${NODEFERRY_ALLOW_NONROOT:-}" != 1 ]; then
		baduse "必须以 root 运行（默认落点是 /root/.nodeferry）；验证用 NODEFERRY_ALLOW_NONROOT=1 配 NODEFERRY_ROOT"
	fi
}

have_systemctl() {
	[ "${NODEFERRY_SKIP_SYSTEMCTL:-}" = 1 ] && return 1
	command -v systemctl >/dev/null 2>&1
}

# ── 目录规范 ────────────────────────────────────────────────────────────

mk() { # mk <目录> <权限> <用途>
	[ -d "$1" ] || mkdir -p "$1" || fail "创建目录失败: $1"
	chmod "$2" "$1" 2>/dev/null || warn "chmod $2 $1 失败（继续）"
	printf '  %-28s %s  %s\n' "$1" "$2" "$3"
}

do_layout() {
	note "按目录规范整理 $ROOT（落点常量见 internal/rolecfg）"
	mk "$ROOT" 0700 "项目根：nodeferry.yaml / hub.sock 都在这一层"
	mk "$ROOT/bin" 0755 "二进制 nodeferry（+ nodeferry.bak）"
	mk "$ROOT/pki" 0700 "pki：ca.crt / ca.key / hub.crt / hub.key"
	mk "$ROOT/kubeconfig" 0700 "kubeconfig：<集群名>.conf（0600）登记凭据"
	mk "$ROOT/enroll-tokens" 0700 "enroll-tokens：<machine-id>.yaml 一次性入网凭据原件"
	mk "$ROOT/logs" 0700 "logs：运维导出（如 --report logs/last.json）"
	[ -f "$ROOT/nodeferry.yaml" ] || note "提示：nodeferry.yaml 由 \`nodeferry config init\` 生成（没有它时也只能跑到"缺 listen.address"这一步）"
}

# ── 二进制（规则在仓库根的 install.sh）─────────────────────────────────

find_install_sh() {
	for c in "$SRC_DIR/install.sh" "$SRC_DIR/../install.sh"; do
		[ -f "$c" ] && { printf '%s\n' "$c"; return 0; }
	done
	return 1
}

run_install_sh() { # run_install_sh <install|update|uninstall>
	action=$1
	sh_path=$(find_install_sh) || baduse "找不到 install.sh：把仓库根的 install.sh 与本脚本一起带上，或先手动装好 $BIN"
	src=${NODEFERRY_BIN_SRC:-}
	if [ -n "$src" ] && [ "$action" != uninstall ]; then
		[ -f "$src" ] || baduse "NODEFERRY_BIN_SRC 指向的文件不存在: $src"
		stage=$(mktemp -d) || fail "创建临时目录失败"
		trap 'rm -rf "$stage"' EXIT INT TERM
		cp "$src" "$stage/nodeferry" || fail "复制产物失败: $src"
		[ -f "$src.sha256" ] && cp "$src.sha256" "$stage/nodeferry.sha256"
		( cd "$stage" && NODEFERRY_BIN_DIR="$ROOT/bin" sh "$sh_path" "$action" ) || fail "install.sh $action 失败"
		rm -rf "$stage"
		trap - EXIT INT TERM
		return 0
	fi
	( cd "$(dirname "$sh_path")" && NODEFERRY_BIN_DIR="$ROOT/bin" sh "$sh_path" "$action" ) || fail "install.sh $action 失败"
}

# ── systemd 单元 ────────────────────────────────────────────────────────

find_unit_src() {
	if [ -n "${NODEFERRY_UNIT_SRC:-}" ]; then
		[ -f "$NODEFERRY_UNIT_SRC" ] || baduse "NODEFERRY_UNIT_SRC 指向的文件不存在: $NODEFERRY_UNIT_SRC"
		printf '%s\n' "$NODEFERRY_UNIT_SRC"
		return 0
	fi
	for c in "$SRC_DIR/systemd/$UNIT_NAME" "$SRC_DIR/$UNIT_NAME"; do
		[ -f "$c" ] && { printf '%s\n' "$c"; return 0; }
	done
	return 1
}

install_unit() {
	src=$(find_unit_src) || baduse "找不到单元文件 $UNIT_NAME：把 deploy/systemd/ 与脚本一起带上，或用 NODEFERRY_UNIT_SRC 指定"
	[ -d "$SYSTEMD_DIR" ] || mkdir -p "$SYSTEMD_DIR" || fail "创建目录失败: $SYSTEMD_DIR"
	tmp="$UNIT_DST.tmp.$$"
	if [ "$ROOT" = /root/.nodeferry ]; then
		cat "$src" > "$tmp" || fail "写临时单元失败: $tmp"
	else
		sed -e "s#/root/.nodeferry#$ROOT#g" -e "s#^Environment=HOME=/root\$#Environment=HOME=$HOMEDIR_REQUIRED#" "$src" > "$tmp" ||
			fail "改写单元里的路径失败"
	fi
	chmod 0644 "$tmp"
	if [ -f "$UNIT_DST" ] && cmp -s "$tmp" "$UNIT_DST"; then
		rm -f "$tmp"
		note "systemd 单元已是最新：$UNIT_DST"
		return 0
	fi
	mv -f "$tmp" "$UNIT_DST" || fail "安装单元失败: $UNIT_DST"
	note "已安装 systemd 单元：$UNIT_DST（来源 $src）"
}

# hub 只有在这两样都在时才有意义启动：nodeferry.yaml（配置）与 pki/ca.crt + pki/hub.crt（证书）。
# 缺了就只 enable 不 start——否则 Restart=always 会把它刷成一片失败日志。
run_ready() {
	[ -f "$ROOT/nodeferry.yaml" ] || return 1
	[ -f "$ROOT/pki/ca.crt" ] || return 1
	[ -f "$ROOT/pki/hub.crt" ] || return 1
	return 0
}

# ── 动作 ────────────────────────────────────────────────────────────────

do_install() {
	[ -f "$BIN" ] && baduse "已安装（$("$BIN" version 2>/dev/null | awk 'NR==1 {print $2}')）：$BIN
  要替换二进制请用 update；要重来请先 uninstall"
	do_layout
	run_install_sh install
	install_unit

	if have_systemctl; then
		systemctl daemon-reload || fail "systemctl daemon-reload 失败"
		systemctl enable "$UNIT_NAME" || fail "systemctl enable $UNIT_NAME 失败"
		if run_ready; then
			systemctl restart "$UNIT_NAME" || fail "systemctl restart $UNIT_NAME 失败"
			sleep 2
			systemctl is-active --quiet "$UNIT_NAME" ||
				{ systemctl --no-pager --full status "$UNIT_NAME" | sed -n '1,20p' >&2 || true; fail "hub 没起来：看上面 status 与 journalctl -u $UNIT_NAME -n 50"; }
			note "服务已启动：systemctl is-active $UNIT_NAME → active"
		else
			warn "只 enable 未启动：还缺 nodeferry.yaml 或 pki/{ca.crt,hub.crt}——按下面顺序补齐后 systemctl start $UNIT_NAME"
			warn "  1) nodeferry config init <kubeconfig>（生成 nodeferry.yaml 并登记 Kubeconfig）"
			warn "  2) nodeferry ca init（生成 pki/）"
			warn "  3) 编辑 nodeferry.yaml 的 listen.address 为节点能连到的 IP"
			warn "  4) systemctl start $UNIT_NAME"
		fi
	else
		warn "跳过 systemctl（未找到 systemd 或 NODEFERRY_SKIP_SYSTEMCTL=1）：单元已就位但没有 enable"
	fi
	note "自检：nodeferry config check、nodeferry status（连不上退 4 表示 hub 没在听）"
}

do_update() {
	[ -f "$BIN" ] || baduse "未安装：$BIN（首次部署用 install）"
	do_layout
	run_install_sh update
	install_unit
	if have_systemctl; then
		systemctl daemon-reload || fail "systemctl daemon-reload 失败"
		if systemctl is-enabled --quiet "$UNIT_NAME"; then
			systemctl restart "$UNIT_NAME" || fail "systemctl restart $UNIT_NAME 失败"
			note "已重启 $UNIT_NAME（nodeferry.yaml / pki / kubeconfig 未动）"
		else
			note "单元未启用（enable 由 install 做）：二进制与单元已更新"
		fi
	else
		warn "跳过 systemctl：二进制与单元已更新，但没有重启服务"
	fi
}

do_uninstall() {
	if have_systemctl; then
		systemctl disable --now "$UNIT_NAME" >/dev/null 2>&1 || true
		note "已停用 $UNIT_NAME（本来没启用也不报错）"
	fi
	if [ -f "$UNIT_DST" ]; then
		rm -f "$UNIT_DST" || fail "删除失败: $UNIT_DST"
		note "已删除单元：$UNIT_DST"
		have_systemctl && { systemctl daemon-reload || true; }
	else
		note "单元不存在（$UNIT_DST），无需删除"
	fi
	rm -f "$BIN" "$ROOT/bin/nodeferry.bak" && note "已删除二进制"
	warn "保留 nodeferry.yaml / pki/ / kubeconfig/ / enroll-tokens/：那些是配置与凭据，删了不可逆"
}

case "${1:-}" in
	layout)    check_root_shape; do_layout ;;
	install)   check_root_shape; do_install ;;
	update)    check_root_shape; do_update ;;
	uninstall) check_root_shape; do_uninstall ;;
	-h|--help|help) usage ;;
	"")        usage >&2; baduse "缺少动作：需要 layout、install、update 或 uninstall" ;;
	*)         usage >&2; baduse "未知动作: $1（只有 layout、install、update、uninstall）" ;;
esac
