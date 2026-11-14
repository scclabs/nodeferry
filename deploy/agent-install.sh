#!/bin/sh
# nodeferry agent 部署脚本（在**节点上**以 root 运行）。四个动作，没有其他选项。
#
#   sh agent-install.sh layout     只按目录规范创建/修正在用到的目录（不动二进制与配置）
#   sh agent-install.sh install    首次部署：目录规范 + 二进制 + agent.yaml + systemd 单元 + 接入自检
#   sh agent-install.sh update     更新：换二进制与单元，保留配置/凭据/状态；重启服务
#   sh agent-install.sh uninstall  停服务、禁用并删除单元；数据默认保留
#   sh agent-install.sh -h         帮助
#
# 它做的是**节点侧收尾**：确保项目文件都在一个根目录（默认 /root/.nodeferry，见 deploy/README.md
# 的目录规范）、把 agent.yaml 按规范渲染好、装 systemd 单元、并跑一次 `agent run --once` 证明
# "能接入"。二进制的安装规则**不在这里重复一份**：交给仓库根的 install.sh（原子替换、sha256
# 校验、版本自检都在那边），本脚本只按动作调它。
#
# 入网凭据（enroll.yaml）是**投放物**，不由本脚本生成：先在执行机跑
#   nodeferry hub token issue --machine-id <节点 machine-id>
# 再把那份 <machine-id>.yaml 投放到节点的 <根>/enroll.yaml（0600）。本脚本只在投放后做检查。
# 已经入网（mTLS 阶段、pki/agent.crt 已在）的机器用 NODEFERRY_ENROLLED=1 跳过这项要求。
#
# 环境变量（默认值即生产值；调试/验证才需要覆盖）：
#   NODEFERRY_ROOT=/root/.nodeferry      项目根。**必须**是名为 .nodeferry 的目录：二进制只按
#                                        $HOME 找配置，没有第二个开关，所以这里的约束是硬的。
#   NODEFERRY_SYSTEMD_DIR=/etc/systemd/system
#   NODEFERRY_UNIT_SRC=<单元文件路径>     缺省在脚本同级的 systemd/ 或同级目录里找
#   NODEFERRY_HUB=<host:port>            hub 地址；缺省从 enroll.yaml 的 hub: 解析
#   NODEFERRY_BIN_SRC=<产物路径>         指定本地产物（连同可选的 .sha256）交给 install.sh
#   NODEFERRY_ENROLLED=1                 已入网，不再要求 enroll.yaml
#   NODEFERRY_FORCE_CONFIG=1             允许覆盖已存在的 agent.yaml（默认拒绝）
#   NODEFERRY_SKIP_SELFCHECK=1           跳过 `agent run --once`（hub 暂时不可达时）
#   NODEFERRY_SKIP_SYSTEMCTL=1           不调用 systemctl（验证脚本、或没有 systemd 的环境）
#   NODEFERRY_ALLOW_NONROOT=1            非 root 也继续（只用于在临时目录里验证）
#   NODEFERRY_PURGE=1                    配合 uninstall：额外删除二进制与运行残留
#
# 退出码：0 成功 ｜ 1 执行中失败（自检不过、写文件失败）｜ 2 用法错误、权限不足或状态不匹配
#
# 边界：不动 /etc/kubernetes 与 /etc/containerd（那是 kubelet/containerd 自己的位置，
# 由 prep/cutover/join 动作在搬运时按需改），不装 kubectl，不配 SSH。
set -u
LC_ALL=C
export LC_ALL

PROG=${0##*/}
ROOT=${NODEFERRY_ROOT:-/root/.nodeferry}
SYSTEMD_DIR=${NODEFERRY_SYSTEMD_DIR:-/etc/systemd/system}
UNIT_NAME=nodeferry-agent.service
UNIT_DST=$SYSTEMD_DIR/$UNIT_NAME
BIN=$ROOT/bin/nodeferry
AGENT_YAML=$ROOT/agent.yaml
ENROLL=$ROOT/enroll.yaml
STATE_DIR=$ROOT/state
TOOLS_DIR=$ROOT/tools
LOGS_DIR=$ROOT/logs
PKI_DIR=$ROOT/pki
SRC_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
HOMEDIR_REQUIRED=$(dirname "$ROOT")

usage() {
	cat <<EOF
$PROG — nodeferry agent 部署脚本（四个动作，无其他选项）

用法: sh $PROG <layout|install|update|uninstall>

  layout      只创建/修正目录规范（bin pki state tools tools/logs logs），不动别的。
  install     首次部署：目录规范 → 二进制 → agent.yaml → systemd 单元 → \`agent run --once\` 自检。
  update      更新二进制与单元（保留 agent.yaml / 凭据 / 状态），然后重启服务。
  uninstall   停服务、禁用、删单元。配置、凭据与状态默认保留；NODEFERRY_PURGE=1 才删二进制与运行残留。

项目根: $ROOT（**必须**叫 .nodeferry：二进制只按 \$HOME 找配置，没有第二个开关）
单元落点: $UNIT_DST
入网凭据: $ENROLL（由执行机的 \`hub token issue\` 生成后投放，本脚本不生成）

退出码: 0 成功 ｜ 1 执行中失败 ｜ 2 用法错误/权限不足/状态不匹配
EOF
}

note() { printf '%s: %s\n' "$PROG" "$1"; }
warn() { printf '%s: 警告: %s\n' "$PROG" "$1" >&2; }
fail() { printf '%s: 错误: %s\n' "$PROG" "$1" >&2; exit 1; }
baduse() { printf '%s: 错误: %s\n' "$PROG" "$1" >&2; exit 2; }

# ── 前置检查 ────────────────────────────────────────────────────────────

# 项目根必须是名为 .nodeferry 的目录。这不是形式主义：二进制用 os.UserHomeDir() 拼
# $HOME/.nodeferry，配置里也没有"根目录"这一项——把根放在别处，二进制一个文件都读不到。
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
		baduse "必须以 root 运行（agent 要写 /etc/kubernetes、/etc/containerd 并重启 kubelet/containerd）
  只在临时目录里验证脚本用 NODEFERRY_ALLOW_NONROOT=1，不要拿它上生产"
	fi
	if [ "$SYSTEMD_DIR" = /etc/systemd/system ] && [ "$(id -u)" != 0 ] && [ "${NODEFERRY_SKIP_SYSTEMCTL:-}" != 1 ]; then
		baduse "写 $SYSTEMD_DIR 需要 root；验证请同时给 NODEFERRY_SYSTEMD_DIR 与 NODEFERRY_SKIP_SYSTEMCTL=1"
	fi
}

have_systemctl() {
	[ "${NODEFERRY_SKIP_SYSTEMCTL:-}" = 1 ] && return 1
	command -v systemctl >/dev/null 2>&1
}

# ── 目录规范 ────────────────────────────────────────────────────────────

# 权限与 internal/rolecfg、internal/agent/state、internal/agent/actions 的落点一致：
# 根与状态/PKI/工具目录 0700，二进制目录 0755，动作日志 0700（里面有明文 token）。
mk() { # mk <目录> <权限> <用途>
	[ -d "$1" ] || mkdir -p "$1" || fail "创建目录失败: $1"
	chmod "$2" "$1" 2>/dev/null || warn "chmod $2 $1 失败（继续）"
	printf '  %-28s %s  %s\n' "$1" "$2" "$3"
}

do_layout() {
	note "按目录规范整理 $ROOT（负责方：本脚本；落点常量见 internal/rolecfg）"
	mk "$ROOT" 0700 "项目根：agent.yaml 与 pki/ state/ tools/ 都在这一层"
	mk "$ROOT/bin" 0755 "二进制 nodeferry（+ nodeferry.bak）"
	mk "$PKI_DIR" 0700 "pki：agent.crt / agent.key / hub-ca.crt（信任锚）"
	mk "$STATE_DIR" 0700 "state：本地进度账（actions.jsonl，0600，append-only）"
	mk "$TOOLS_DIR" 0700 "tools：节点工作目录（join 凭据与日志）"
	mk "$TOOLS_DIR/logs" 0700 "tools/logs：kubeadm join 日志（含明文 token，只给 root）"
	mk "$LOGS_DIR" 0700 "logs：运维导出（如 --report logs/last.json）"
}

# ── 二进制（规则在仓库根的 install.sh，这里只调它）─────────────────────

find_install_sh() {
	for c in "$SRC_DIR/install.sh" "$SRC_DIR/../install.sh"; do
		[ -f "$c" ] && { printf '%s\n' "$c"; return 0; }
	done
	return 1
}

# 调 install.sh。NODEFERRY_BIN_SRC 给的是"别处的产物"时，先把它与同名 .sha256 摆到一个
# 临时目录里再调——install.sh 只从**它自己所在目录**取产物，把规则改到它那边才是对的。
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

# ── agent.yaml ──────────────────────────────────────────────────────────

# hub 地址：优先环境变量，其次从投放过来的 enroll.yaml 里读（那份文件本来就带着 hub:）。
hub_from_enroll() {
	[ -f "$ENROLL" ] || return 1
	awk '/^[[:space:]]*hub:[[:space:]]*/ {sub(/^[[:space:]]*hub:[[:space:]]*/, ""); gsub(/[[:space:]"'"'"']/, ""); print; exit}' "$ENROLL"
}

render_agent_yaml() {
	hub=${NODEFERRY_HUB:-}
	if [ -z "$hub" ]; then
		hub=$(hub_from_enroll) || true
	fi
	[ -n "$hub" ] || baduse "不知道 hub 地址：投放 $ENROLL（它的 hub: 就是地址），或用 NODEFERRY_HUB=<host:port> 指定"
	case "$hub" in
		*:*) : ;;
		*) baduse "hub 地址必须是 host:port 形态，当前为 $hub" ;;
	esac

	# 与 internal/rolecfg.DefaultAgent 的默认值同形，只是写成显式路径：这台机器上每个文件
	# 落在哪儿，读这一份就知道，不必再去翻代码默认值。权限 0600（配置里可能有 fingerprint）。
	content=$(cat <<EOF
# nodeferry agent 配置（由 deploy/agent-install.sh 生成；权限 0600）
#
# 落点与 internal/rolecfg 的默认值一致，写成显式路径只为自解释。
# hub 地址也可省略（首次入网时从 tokenFile 里读），这里写出来是为了 doctor 一眼能看到连谁。
hub: $hub
trustAnchor:
  # hub CA（信任锚）：首次入网时由 tokenFile 里的证书写到这里；缺了它 agent 拒绝连接。
  caCert: $PKI_DIR/hub-ca.crt
tokenFile: $ENROLL
stateDir: $STATE_DIR
toolsDir: $TOOLS_DIR
pki:
  cert: $PKI_DIR/agent.crt
  key: $PKI_DIR/agent.key
log:
  level: info
  format: text
EOF
)

	if [ -f "$AGENT_YAML" ]; then
		if [ "$(cat "$AGENT_YAML")" = "$content" ]; then
			note "agent.yaml 已是最新（内容一致，未改动）"
			return 0
		fi
		if [ "${NODEFERRY_FORCE_CONFIG:-}" != 1 ]; then
			baduse "已存在不同的 $AGENT_YAML，拒绝覆盖
  先看清差异（可能是运维手工改过的），确认要换成规范内容再加 NODEFERRY_FORCE_CONFIG=1"
		fi
		warn "覆盖已存在的 agent.yaml（NODEFERRY_FORCE_CONFIG=1）"
	fi
	( umask 077; printf '%s\n' "$content" > "$AGENT_YAML" ) || fail "写 $AGENT_YAML 失败"
	chmod 0600 "$AGENT_YAML"
	note "已写入 $AGENT_YAML（0600，hub=$hub）"
}

# ── 入网凭据 ────────────────────────────────────────────────────────────

check_enroll() {
	if [ -f "$PKI_DIR/agent.crt" ] || [ "${NODEFERRY_ENROLLED:-}" = 1 ]; then
		note "已入网（$PKI_DIR/agent.crt 在）：不要求 enroll.yaml"
		return 0
	fi
	if [ ! -f "$ENROLL" ]; then
		baduse "缺少入网凭据 $ENROLL
  在执行机跑：nodeferry hub token issue --machine-id \$(cat /etc/machine-id)
  把输出给到的那份 <machine-id>.yaml 投放到这里（0600），再重跑本脚本"
	fi
	perm=$(ls -l "$ENROLL" | awk '{print $1}')
	case "$perm" in
		*rw-------*) : ;;
		*) warn "enroll.yaml 权限不是 0600（$perm）：这是一次性凭据，收紧它"; chmod 0600 "$ENROLL" ;;
	esac
	note "入网凭据在位：$ENROLL"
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

# 单元文件里的路径按项目约定写成 /root/.nodeferry 与 HOME=/root；根不是默认值时在这里改写
# （sed 两处：路径、HOME），这样"默认情况直接可拷、换根也能装"两件事同时成立。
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

# ── 动作 ────────────────────────────────────────────────────────────────

do_install() {
	[ -f "$BIN" ] && baduse "已安装（$("$BIN" version 2>/dev/null | awk 'NR==1 {print $2}')）：$BIN
  要替换二进制请用 update；要重来请先 uninstall"
	do_layout
	run_install_sh install
	check_enroll
	render_agent_yaml
	install_unit

	if [ "${NODEFERRY_SKIP_SELFCHECK:-}" != 1 ]; then
		note "接入自检：agent run --once（会消费一次性凭据并落 pki/agent.crt、pki/hub-ca.crt）"
		if HOME="$HOMEDIR_REQUIRED" "$BIN" agent run --once; then
			note "自检通过：这台机器能连上 hub"
		else
			fail "接入自检失败：上面那行就是原因（hub 地址 / token 是否已被别的机器用过 / 网络）
  修好之后重跑本脚本即可；已经有 pki/agent.crt 的机器不需要新 token"
		fi
	fi

	if have_systemctl; then
		systemctl daemon-reload || fail "systemctl daemon-reload 失败"
		systemctl enable --now "$UNIT_NAME" || fail "systemctl enable --now $UNIT_NAME 失败"
		sleep 2
		if systemctl is-active --quiet "$UNIT_NAME"; then
			note "服务已启动：systemctl is-active $UNIT_NAME → active"
		else
			systemctl --no-pager --full status "$UNIT_NAME" | sed -n '1,20p' >&2 || true
			fail "服务没起来：看上面 status 与 journalctl -u $UNIT_NAME -n 50"
		fi
	else
		warn "跳过 systemctl（未找到 systemd 或 NODEFERRY_SKIP_SYSTEMCTL=1）：单元已就位但没有启动服务"
	fi
	note "下一步：sh agent-ctl.sh doctor（目录规范 + 配置 + 接入一次过）"
}

do_update() {
	[ -f "$BIN" ] || baduse "未安装：$BIN（首次部署用 install）"
	do_layout
	run_install_sh update
	check_enroll
	render_agent_yaml
	install_unit
	if have_systemctl; then
		systemctl daemon-reload || fail "systemctl daemon-reload 失败"
		systemctl restart "$UNIT_NAME" || fail "systemctl restart $UNIT_NAME 失败"
		note "已重启 $UNIT_NAME（配置与凭据未动）"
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

	if [ "${NODEFERRY_PURGE:-}" = 1 ]; then
		if sh_path=$(find_install_sh); then
			( cd "$(dirname "$sh_path")" && NODEFERRY_BIN_DIR="$ROOT/bin" sh "$sh_path" uninstall ) || warn "install.sh uninstall 失败（继续）"
		else
			rm -f "$BIN" "$ROOT/bin/nodeferry.bak" && note "已删除二进制"
		fi
		rm -rf "$STATE_DIR" "$TOOLS_DIR" "$LOGS_DIR" && note "已删除 state/ tools/ logs/"
		warn "保留 agent.yaml / enroll.yaml / pki（身份与配置，删了不可逆）：确认不再用这台机器时手工删 $ROOT"
	else
		note "配置、凭据、状态一律保留（要连运行残留一起删就用 NODEFERRY_PURGE=1）"
	fi
}

# ── 入口 ────────────────────────────────────────────────────────────────

case "${1:-}" in
	layout)    check_root_shape; do_layout ;;
	install)   check_root_shape; do_install ;;
	update)    check_root_shape; do_update ;;
	uninstall) check_root_shape; do_uninstall ;;
	-h|--help|help) usage ;;
	"")        usage >&2; baduse "缺少动作：需要 layout、install、update 或 uninstall" ;;
	*)         usage >&2; baduse "未知动作: $1（只有 layout、install、update、uninstall）" ;;
esac
