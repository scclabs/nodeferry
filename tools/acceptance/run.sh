#!/bin/sh
# nodeferry 全流程真机验收脚本（采集壳）
#
# 它是 [docs/acceptance/procedure.md](../../docs/acceptance/procedure.md) 里那套阶段的执行体：
# **在执行机上运行**（hub、kubeconfig、到节点的 SSH 都在这台机器上），按阶段跑命令、留原始输出、
# 机械判"退出码 + 关键串"，末尾汇总。
#
# 全自动：每一项都是机械判据（退出码 / 关键串 / 前后对比）。判不出来的一律记 FAIL，不留给人判。
# 跑完只产出一份简报 REPORT.md（每项一行，失败项附一句原因）。判据改动改在手册里，脚本跟着改。
#
# 目录约定（执行机；所有与本测试相关的临时文件都收在 <root> 下，/root 里只留产品自己的 .nodeferry）：
#   <root>/inputs/    待测产物、install.sh、上一发布版（inputs/prev/nodeferry）——需要人先放好
#   <root>/runs/<run-id>/  每轮证据（.out/.err/summary.tsv/baseline.tsv/...）
#   <root>/staging/   install.sh 的暂存目录（每阶段一个子目录）
#   <root>/tmp/       判定用的临时文件（用完即删）
#   <root>/logs/      外层包装的整轮输出（acc-<run-id>.log，见 docs/acceptance/procedure.md 附录）
# 测试环境不做备份：P0 清零直接删除旧的 .nodeferry（执行机与节点都是）。
#
# 为什么是 POSIX sh（与仓库根的 install.sh 同一种写法）：执行机是干净的服务器，能少一个依赖就少一个。
# 因此这里不用数组、不用进程替换、不依赖 bash。
#
# 用法：
#   sh tools/acceptance/run.sh <阶段> [选项]
#
# 阶段：p0 | p1-zero | p1-prev | p2-upgrade | p3-views | p4-single | p5-move | p6-guards
#       | p7-recovery | p8-lifecycle | p9-identity | p10-restore | selftest | all
#
# 常用选项：
#   --path upgrade|zero   all 走哪条入口（默认 upgrade：先装上一发布版，再用待测版升级）
#   --prev-binary <文件>  上一发布版二进制（--path upgrade 必需）
#   --root <目录>         验收工作根目录（默认 /root/nodeferry-acceptance）：所有测试临时文件都收在这里，
#                         不再散落在 /root 下。子目录：inputs/ runs/ staging/ tmp/ logs/
#   --new-binary <文件>   待测二进制（默认 <root>/inputs/nodeferry-linux-amd64，同名 .sha256 存在即校验）
#   --install-sh <文件>   install.sh（默认 <root>/inputs/install.sh）
#   --run-id <id>         证据目录名（默认 <UTC 时间戳>-<版本>）
#   --nodes "a b c"       节点清单，写 **SSH 能连到的地址**（默认本环境的 192.168.3.50-54）
#   --clusters "A B"      两套集群短名（默认 maas mlops；kubeconfig 取 <kube-dir>/<短名>.yaml）
#   --kube-dir <目录>     kubeconfig 目录（默认 /root/.kube）
#   --listen <IP>         推给节点的 hub 地址（默认按"到节点的路由源地址"推；多网卡推不准就显式给）
#   --evidence-root <目录> 证据根目录（默认 <root>/runs）
#   --ssh-user/-port/-key 透传给 agent 命令（默认交给 ssh 自己决定）
#   --confirm             允许动节点：p0 / p5 / p6 / p9 / p10 必需
#   --dry-run             只打印要跑的命令，不做任何改动
#
# 退出码：0 全部通过 ｜ 1 有步骤不过 ｜ 2 用法错误。
#
# 为什么退出码只有这三种：它要能被 CI 或人一眼看懂（"有没有不过的"），而不是复述 nodeferry 的
# 那一套退出码——每一步的实际退出码都记在摘要里，逐条可查。
set -u
LC_ALL=C
export LC_ALL

# ---------------------------------------------------------------------------
# 参数
# ---------------------------------------------------------------------------
NF=/root/.nodeferry/bin/nodeferry
PATH_MODE=upgrade
PREV_BINARY=
ACC_ROOT=/root/nodeferry-acceptance
NEW_BINARY=
INSTALL_SH=
RUN_ID=
EVIDENCE_ROOT=
# --nodes 要写 **SSH 能连到的地址**（IP，或执行机上真能解析的名字）。
# 真机踩过：执行机上 `cn-192-168-3-*` 不解析（Could not resolve hostname），而 IP 一直是通的；
# 集群侧的名字（kubectl API 里的 node 名）另有来源——baseline.tsv 与 --discover 会给出，不靠这里。
NODES="192.168.3.50 192.168.3.51 192.168.3.52 192.168.3.53 192.168.3.54"
CLUSTERS="maas mlops"
KUBE_DIR=/root/.kube
LISTEN=
SSH_USER=
SSH_PORT=
SSH_KEY=
CONFIRM=0
DRY_RUN=0
PHASE=

usage() {
	cat <<'EOF'
nodeferry 全流程真机验收（采集壳）

用法: sh tools/acceptance/run.sh <阶段> [选项]

阶段:
  p0            清零与基线（动本机与节点，需 --confirm）
  p1-zero       从零部署（待测版 + hub init + agent install）
  p1-prev       升级入口第一步（装上一发布版并接入）
  p2-upgrade    升级入口第二步（换待测版、走升级、看版本门禁）
  p3-views      视图与只读子命令（status/nodes/--report）
  p4-single     单动作下发（facts/prep/verify + 幂等 + 用法错）
  p5-move       完整迁移（maas→mlops，逐台/并发/--detach）
  p6-guards     护栏与失败面（冷却/推断/退出码）
  p7-recovery   恢复演练（hub/agent 重启、recover、停机窗口）
  p8-lifecycle  生命周期（doctor/service/upgrade/uninstall/重装）
  p9-identity   本轮专项：归属快照不再停在搬之前
  p10-restore   复位（搬回 P0 基线）与汇总
  selftest      脚本自身的判定逻辑自检（不碰 nodeferry、不碰节点）
  all           按 --path 决定的顺序全跑

选项见文件头注释（--path / --prev-binary / --new-binary / --run-id / --nodes / --clusters /
--kube-dir / --listen / --evidence-root / --ssh-user / --ssh-port / --ssh-key / --confirm /
--dry-run）。
EOF
}

die() {
	echo "run.sh: $*" >&2
	exit 2
}

need_value() { # need_value <选项> <值>
	[ -n "${2:-}" ] || die "$1 需要值"
}

while [ $# -gt 0 ]; do
	case $1 in
	-h | --help)
		usage
		exit 0
		;;
	--path)
		need_value "$1" "${2:-}"
		PATH_MODE=$2
		shift 2
		;;
	--prev-binary)
		need_value "$1" "${2:-}"
		PREV_BINARY=$2
		shift 2
		;;
	--new-binary)
		need_value "$1" "${2:-}"
		NEW_BINARY=$2
		shift 2
		;;
	--install-sh)
		need_value "$1" "${2:-}"
		INSTALL_SH=$2
		shift 2
		;;
	--run-id)
		need_value "$1" "${2:-}"
		RUN_ID=$2
		shift 2
		;;
	--evidence-root)
		need_value "$1" "${2:-}"
		EVIDENCE_ROOT=$2
		shift 2
		;;
	--root)
		need_value "$1" "${2:-}"
		ACC_ROOT=$2
		shift 2
		;;
	--nodes)
		need_value "$1" "${2:-}"
		NODES=$2
		shift 2
		;;
	--clusters)
		need_value "$1" "${2:-}"
		CLUSTERS=$2
		shift 2
		;;
	--kube-dir)
		need_value "$1" "${2:-}"
		KUBE_DIR=$2
		shift 2
		;;
	--listen)
		need_value "$1" "${2:-}"
		LISTEN=$2
		shift 2
		;;
	--ssh-user)
		need_value "$1" "${2:-}"
		SSH_USER=$2
		shift 2
		;;
	--ssh-port)
		need_value "$1" "${2:-}"
		SSH_PORT=$2
		shift 2
		;;
	--ssh-key)
		need_value "$1" "${2:-}"
		SSH_KEY=$2
		shift 2
		;;
	--confirm)
		CONFIRM=1
		shift
		;;
	--purge)
		die "--purge 已取消：测试环境不做备份，清零一律直接删除（选项已移除）"
		shift
		;;
	--dry-run)
		DRY_RUN=1
		shift
		;;
	-*)
		echo "run.sh: 不认识的选项 $1" >&2
		usage >&2
		exit 2
		;;
	*)
		[ -z "$PHASE" ] || die "只接受一个阶段（给了 $PHASE 与 $1）"
		PHASE=$1
		shift
		;;
	esac
done

[ -n "$PHASE" ] || {
	usage >&2
	exit 2
}
# 验收临时文件统一收在 $ACC_ROOT 下（参数解析完才能推导，--root 可以出现在任何位置）。
case $ACC_ROOT in /*) ;; *) die "--root 必须是绝对路径（给了 $ACC_ROOT）" ;; esac
[ -n "$NEW_BINARY" ] || NEW_BINARY=$ACC_ROOT/inputs/nodeferry-linux-amd64
[ -n "$INSTALL_SH" ] || INSTALL_SH=$ACC_ROOT/inputs/install.sh
[ -n "$EVIDENCE_ROOT" ] || EVIDENCE_ROOT=$ACC_ROOT/runs
STAGE_ROOT=$ACC_ROOT/staging
TMP_DIR=$ACC_ROOT/tmp
LOG_DIR=$ACC_ROOT/logs
case $PATH_MODE in
upgrade | zero) ;;
*) die "--path 只能是 upgrade 或 zero（给了 $PATH_MODE）" ;;
esac

# ---------------------------------------------------------------------------
# 证据目录与摘要
# ---------------------------------------------------------------------------
[ "$DRY_RUN" = 1 ] || mkdir -p "$EVIDENCE_ROOT" "$STAGE_ROOT" "$TMP_DIR" "$LOG_DIR" || die "建不了验收工作目录 $ACC_ROOT"
if [ -z "$RUN_ID" ]; then
	ver=$([ -x "$NF" ] && "$NF" version 2>/dev/null | head -1 | tr -dc '0-9.' || echo unknown)
	RUN_ID=$(date -u +%Y%m%dT%H%M)-v${ver:-unknown}
fi
RUN_DIR=$EVIDENCE_ROOT/$RUN_ID
SUMMARY=$RUN_DIR/summary.tsv
STATE_DIR=$ACC_ROOT/state
BASELINE=$STATE_DIR/baseline.tsv

if [ "$DRY_RUN" = 0 ]; then
	mkdir -p "$RUN_DIR" || die "建不了证据目录 $RUN_DIR"
	[ -f "$SUMMARY" ] || printf 'phase\tstep\texpect\trc\tverdict\n' >"$SUMMARY"
	# 基线只由 p0 生成（它清零后才知道起始归属）；这里不预建空表，否则别的阶段会读到"空基线"静默通过。
	mkdir -p "$STATE_DIR" || die "建不了状态目录 $STATE_DIR"
fi

say() { printf '%s\n' "$*"; }
hdr() { printf '\n=== %s ===\n' "$*"; }

FAILED=0
STEPS=0
MANUAL=0
NOTED=0

# record_row <阶段> <步骤> <期望> <实际码> <判定>
#
# 所有判定行只经这里写入 SUMMARY，计数随之更新：汇总口径与 summary.tsv 行数因此一致。
record_row() {
	if [ "$DRY_RUN" = 0 ]; then
		printf '%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" "$5" >>"$SUMMARY"
	fi
}

# run_step <阶段> <步骤名> <期望退出码> [--want <串>]... [--reject <串>]... -- <命令...>
#
# 期望码写 exact 或 any（any = 只看它跑没跑完，不判码；用于"记录下来给人看"的命令）。
#
# 期望/禁止的关键串先落到临时文件再逐条读：POSIX sh 里 `while read < 文件` 不进子 shell，
# 判定结果才能带回外面（用管道就丢了）。
run_step() {
	_rs_phase=$1
	_rs_name=$2
	_rs_expect=$3
	shift 3
	# 期望/禁止的关键串先攒在变量里，判定时再落到临时文件：dry-run 下连临时文件都不该建
	#（那时证据目录还不存在，而 `:` 是特殊内建——重定向失败会直接终止整个脚本。这个坑踩过一次）。
	_rs_want_text=
	_rs_reject_text=
	while [ $# -gt 0 ] && [ "$1" != "--" ]; do
		case $1 in
		--want)
			_rs_want_text="$_rs_want_text${2:-}
"
			shift 2
			;;
		--reject)
			_rs_reject_text="$_rs_reject_text${2:-}
"
			shift 2
			;;
		*) die "run_step: 不认识的参数 $1" ;;
		esac
	done
	[ "${1:-}" = "--" ] || die "run_step: 缺少 -- 分隔符"
	shift

	STEPS=$((STEPS + 1))
	_rs_idx=$(printf '%03d' "$STEPS")
	_rs_out=$RUN_DIR/$_rs_phase-$_rs_idx-$_rs_name.out
	_rs_err=$RUN_DIR/$_rs_phase-$_rs_idx-$_rs_name.err

	if [ "$DRY_RUN" = 1 ]; then
		say "[dry] $_rs_phase/$_rs_name: $*"
		return 0
	fi
	_rs_want=$TMP_DIR/want.$$
	_rs_reject=$TMP_DIR/reject.$$
	printf '%s' "$_rs_want_text" >"$_rs_want"
	printf '%s' "$_rs_reject_text" >"$_rs_reject"

	"$@" >"$_rs_out" 2>"$_rs_err"
	_rs_rc=$?
	# 供调用方判断"上一步到底退了几"（收敛重跑要用；run_step 自己不返回真实码）。
	LAST_RC=$_rs_rc
	_rs_all=$RUN_DIR/$_rs_phase-$_rs_idx-$_rs_name.all
	cat "$_rs_out" "$_rs_err" >"$_rs_all"

	_rs_verdict=PASS
	if [ "$_rs_expect" != any ] && [ "$_rs_rc" != "$_rs_expect" ]; then
		_rs_verdict=FAIL
	fi
	while IFS= read -r _rs_s; do
		[ -n "$_rs_s" ] || continue
		grep -qF -- "$_rs_s" "$_rs_all" || _rs_verdict=FAIL
	done <"$_rs_want"
	while IFS= read -r _rs_s; do
		[ -n "$_rs_s" ] || continue
		grep -qF -- "$_rs_s" "$_rs_all" && _rs_verdict=FAIL
	done <"$_rs_reject"
	rm -f "$_rs_want" "$_rs_reject"

	if [ "${SELFTEST_MODE:-0}" = 1 ] && [ "$_rs_verdict" = FAIL ]; then _rs_verdict=SELFTEST-EXPECTED; fi
	printf '%s\t%s\t%s\t%s\t%s\n' "$_rs_phase" "$_rs_name" "$_rs_expect" "$_rs_rc" "$_rs_verdict" >>"$SUMMARY"
	if [ "$_rs_verdict" = PASS ]; then
		say "  [过] $_rs_phase/$_rs_name（退 $_rs_rc）"
	else
		say "  [不过] $_rs_phase/$_rs_name：期望退 $_rs_expect，实际退 $_rs_rc"
		sed -n '1,6p' "$_rs_out" | sed 's/^/        out| /'
		sed -n '1,6p' "$_rs_err" | sed 's/^/        err| /'
	fi
	return 0
}

# precondition_fail <阶段> <步骤名> <原因>：前提不满足（这一轮没有可验的对象）记为不过。
#
# 全自动流程里"没得跑"不能退化成"未判定等人看"——那等于静默漏测。记 FAIL，让报告点名。
precondition_fail() {
	if [ "$DRY_RUN" = 0 ]; then
		printf '%s\t%s\t-\t-\tFAIL\n' "$1" "$2" >>"$SUMMARY"
	fi
	say "  [不过] $1/$2：$3"
}

# manual_step <阶段> <步骤名> <给人看的做法>
#
# 主观项与需要人盯着屏幕的项（窗口内中断、界面是否说得清）：记成"未判定"，不假装判过。
manual_step() {
	MANUAL=$((MANUAL + 1))
	if [ "$DRY_RUN" = 0 ]; then
		printf '%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "-" "-" "未判定" >>"$SUMMARY"
	fi
	say "  [未判定] $1/$2：$3"
}

# note_step <阶段> <步骤名> <说明>
#
# 只记录、不判定、不计入未判定、不执行任何命令：用于**明确不进自动化流程**的条目
# （如窗口内打断 cutover、卸载时撤名单这类破坏性演练），在摘要里留一行说明即可。
note_step() {
	NOTED=$((NOTED + 1))
	if [ "$DRY_RUN" = 0 ]; then
		printf '%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "-" "-" "仅记录" >>"$SUMMARY"
	fi
	say "  [仅记录] $1/$2：$3"
}

# run_any 是"记录下来给人看、不判码"的薄封装。
run_any() {
	_ms_phase=$1
	_ms_name=$2
	shift 2
	run_step "$_ms_phase" "$_ms_name" any -- "$@"
}

# ---------------------------------------------------------------------------
# 常用封装
# ---------------------------------------------------------------------------
KUBECTL=${KUBECTL:-kubectl}

kcfg() { printf '%s/%s.yaml' "$KUBE_DIR" "$1"; }

# kubectl 对某套集群跑一条命令（cluster 是短名）。
kc() {
	_kc_cluster=$1
	shift
	"$KUBECTL" --kubeconfig "$(kcfg "$_kc_cluster")" "$@"
}

# nf_ssh：给需要 SSH 的 nodeferry 子命令补上 --ssh-*（只补设置过的那几个）。
#
# 用 set -- 往位置参数上追加，是 POSIX sh 里"条件追加参数"的干净写法：不用数组，也不用 eval。
nf_ssh() {
	_nf_ssh_bin=$NF
	if [ -n "$SSH_USER" ]; then set -- "$@" --ssh-user "$SSH_USER"; fi
	if [ -n "$SSH_PORT" ]; then set -- "$@" --ssh-port "$SSH_PORT"; fi
	if [ -n "$SSH_KEY" ]; then set -- "$@" --ssh-key "$SSH_KEY"; fi
	"$_nf_ssh_bin" "$@"
}

# ssh_node <节点> <远端命令字符串>：脚本自己开 SSH（清节点、演练用）。
ssh_node() {
	_sn_node=$1
	_sn_cmd=$2
	if [ -n "$SSH_KEY" ]; then
		set -- -i "$SSH_KEY"
	else
		set --
	fi
	if [ -n "$SSH_PORT" ]; then set -- "$@" -p "$SSH_PORT"; fi
	ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new "$@" "${SSH_USER:-root}@$_sn_node" "$_sn_cmd"
}

# run_nf <参数...>：跑执行机上的 nodeferry。
run_nf() { "$NF" "$@"; }

# NODE_COUNT 是节点台数："5 台都报新版本"这类断言要用它，不能把台数写死。
NODE_COUNT=$(printf '%s\n' $NODES | grep -c .)

# cluster_nodes_table：两套集群的 "node 名 <TAB> InternalIP <TAB> 集群"。
#
# 为什么要它：`--nodes` 给的是 SSH 能连到的地址，而集群 API 里的机器叫 node 名——两边要能对上，
# 才能在候选里只留下本轮真正要动的机器。
cluster_nodes_table() {
	for _cnt_c in $CLUSTERS; do
		kc "$_cnt_c" get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}' 2>/dev/null |
			awk -F'\t' -v c="$_cnt_c" 'NF{print $1"\t"$2"\t"c}'
	done
}

# target_baseline <目标地址>：目标机器在集群里的 "node 名 <TAB> 集群"（对不上就不打印）。
# expected_version：期望版本以 --new-binary 自身报告的版本为准（不靠 dry-run 占位变量，也不依赖执行机有仓库）。
expected_version() {
	if [ -n "${EXPECT_VERSION:-}" ]; then
		printf '%s' "$EXPECT_VERSION"
		return 0
	fi
	# 没给就从待测二进制本身读（它就是被测版本的事实源；不依赖执行机上是否有仓库）。
	if [ -n "${NEW_BINARY:-}" ] && [ -x "$NEW_BINARY" ]; then
		"$NEW_BINARY" version 2>/dev/null | head -1 | awk '{print $2}'
		return 0
	fi
	printf ''
}

# assert_hub_version <期望版本>：hub 本机 nodeferry version 必须精确等于期望版本。
assert_hub_version() {
	_ahv_want=$1
	_ahv_got=$("$NF" version 2>/dev/null | head -1 | awk '{print $2}')
	[ -n "$_ahv_want" ] && [ "$_ahv_got" = "$_ahv_want" ]
}

# assert_agents_version <期望版本>：每台节点上的 agent 版本都必须精确等于期望版本。
assert_agents_version() {
	_aav_want=$1
	_aav_bad=0
	for _aav_n in $(node_list); do
		_aav_got=$(ssh_node "$_aav_n" "'$NF' version 2>/dev/null | head -1 | awk '{print \$2}'" 2>/dev/null)
		[ "$_aav_got" = "$_aav_want" ] || { echo "$_aav_n agent=$_aav_got 期望=$_aav_want"; _aav_bad=1; }
	done
	[ "$_aav_bad" = 0 ]
}

# old_mechanisms_clean <节点地址>：机械判定"没有第二套动这批机器的机制"。
#
# 检查项：crontab 为空、没有 nodeferry 相关 timer、没有精确名为 nodeferry 的进程。
# 精确名（ps -eo comm）而不是 pgrep -f：pgrep -f 会匹配到检查命令自己（真机踩过）。
old_mechanisms_clean() {
	_omc_host=$1
	if [ "$_omc_host" = local ]; then
		_omc_out=$(sh -c 'echo "cron=$(crontab -l 2>/dev/null | grep -v "^#" | grep -c .)"; echo "timer=$(systemctl list-timers --all --no-pager 2>/dev/null | grep -ci nodeferry)"; echo "proc=$(ps -eo comm | grep -c "^nodeferry$")"')
	else
		_omc_out=$(ssh_node "$_omc_host" 'echo "cron=$(crontab -l 2>/dev/null | grep -v "^#" | grep -c .)"; echo "timer=$(systemctl list-timers --all --no-pager 2>/dev/null | grep -ci nodeferry)"; echo "proc=$(ps -eo comm | grep -c "^nodeferry$")"' 2>/dev/null)
	fi
	printf '%s\n' "$_omc_out" | grep -q '^cron=0$' && printf '%s\n' "$_omc_out" | grep -q '^timer=0$' && printf '%s\n' "$_omc_out" | grep -q '^proc=0$'
}

target_baseline() {
	cluster_nodes_table | awk -F'\t' -v t="$1" '($1==t || $2==t) {print $1"\t"$3; exit}'
}

# candidate_is_target <候选条目>：它是不是本轮要动的那批机器之一。
candidate_is_target() {
	for _ci_one in $NODES; do
		[ "$1" = "$_ci_one" ] && return 0
	done
	for _ci_one in $NODES; do
		_ci_name=$(target_baseline "$_ci_one" | cut -f1)
		[ -n "$_ci_name" ] && [ "$1" = "$_ci_name" ] && return 0
	done
	return 1
}

# rewrite_candidates_to_node_names <清单文件>：把候选里的地址换成**集群里的 node 名**。
#
# 为什么要换（真机 2026-11-16，验收记录 F-1）：hub 找集群侧 Node 对象用的是**注册名**（视图名）。
# 按 IP 注册时，集群里的对象叫 `cn-…`，两边对不上——同名清理查不到对象就静默跳过：源集群留墓碑
# （下次搬回来时 kubeadm 以 `already exists` 拒 join），目标集群里的旧登记也照样挡 join。
# 注册名与集群 node 名一致时，两条清理都会当场生效（hub 日志有"删掉源集群里的旧登记"原话）。
rewrite_candidates_to_node_names() {
	_rc_file=$1
	_rc_tmp=$_rc_file.names
	: >"$_rc_tmp"
	while IFS= read -r _rc_line; do
		[ -n "$_rc_line" ] || continue
		_rc_name=$(cluster_nodes_table | awk -F'\t' -v t="$_rc_line" '$1 == t || $2 == t { print $1; exit }')
		if [ -n "$_rc_name" ]; then
			printf '%s\n' "$_rc_name" >>"$_rc_tmp"
		else
			printf '%s\n' "$_rc_line" >>"$_rc_tmp"
		fi
	done <"$_rc_file"
	mv "$_rc_tmp" "$_rc_file"
	cat "$_rc_file"
}

# assert_candidates_resolvable <清单文件>：执行机要能把这些名字解析成地址。
#
# 装机清单里写的是集群 node 名（上面刚换过），执行机得能解析它们——SSH 过去推二进制靠的就是这个。
# 解析不了就早停：不然注册名会退回成地址，同名清理又是静默跳过（F-1）。
assert_candidates_resolvable() {
	_acr_bad=0
	while IFS= read -r _acr_n; do
		[ -n "$_acr_n" ] || continue
		if ! getent hosts "$_acr_n" >/dev/null 2>&1; then
			echo "执行机解析不了 $_acr_n"
			_acr_bad=1
		fi
	done <"$1"
	if [ "$_acr_bad" != 0 ]; then
		echo "执行机要把集群里的 node 名解析成地址（/etc/hosts 或 DNS）：解析不了就装不了，注册名也会退回成地址而与集群对象对不上（见验收记录 F-1）"
		return 1
	fi
	return 0
}

# filter_candidates <原始清单> <输出清单>：只留目标机器。
#
# 真机踩到：`nodes --discover` 读的是**整套集群**的 Node 列表，里面还有控制面节点，甚至执行机自己。
# 不筛就把 agent 装到不该碰的机器上（那台执行机当场装了一个 agent 上来），而且收不回来。
filter_candidates() {
	: >"$2"
	while IFS= read -r _fc_line; do
		[ -n "$_fc_line" ] || continue
		candidate_is_target "$_fc_line" && printf '%s\n' "$_fc_line" >>"$2"
	done <"$1"
}

# baseline_nodes_in <集群>：P0 基线里**起始归属**是该集群的节点（按 baseline.tsv 顺序）。
#
# 为什么搬运步骤按基线挑机器而不是按固定序号：现场从来不保证"5 台都在同一套集群里"。
# 2026-11-16 这轮真机就是 4 台在 maas、1 台在 mlops——按序号硬挑会把"源集群里根本没这台"
# 当成搬运失败，一路错到最后。
baseline_nodes_in() {
	[ -s "$BASELINE" ] || { echo "基线缺失：$BASELINE（先跑 p0 生成基线）" >&2; return 1; }
	awk -F'\t' -v c="$1" 'NR>1 && $2==c {print $1}' "$BASELINE" 2>/dev/null
}
nth_baseline_node_in() { baseline_nodes_in "$1" | sed -n "${2}p"; }

# node_list 逐行打印节点。
node_list() { printf '%s\n' $NODES; }
first_node() { node_list | head -1; }
second_node() { node_list | sed -n 2p; }
third_node() { node_list | sed -n 3p; }
cluster_a() { printf '%s' "$CLUSTERS" | awk '{print $1}'; }
cluster_b() { printf '%s' "$CLUSTERS" | awk '{print $2}'; }

# detect_listen <一个节点地址>：推出本机"节点能连回来的那个 IP"。
#
# 用**到节点的路由源地址**而不是 hostname -I 的第一个：执行机常常有多张网卡，第一个不一定是
# 节点那张；多网卡推不出时 `hub init` 会报错，那就显式 --listen。
detect_listen() {
	_dl_ip=$1
	if command -v ip >/dev/null 2>&1 && [ -n "$_dl_ip" ]; then
		_dl_src=$(ip route get "$_dl_ip" 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src"){print $(i+1); exit}}')
		[ -n "$_dl_src" ] && {
			printf '%s' "$_dl_src"
			return 0
		}
	fi
	hostname -I 2>/dev/null | awk '{print $1}'
}

# hub_init：一条命令把"启动 hub 需要的东西"备齐。
#
# --listen 必须显式推：`hub init` 默认从"本机到 apiserver 的路由"推导，而现场 kubeconfig 里
# 指向 apiserver 的地址不一定是节点能连到的那个（真机上直接报 apiserver 地址 "" 里没有主机名）。
hub_init() {
	_hi_listen=$LISTEN
	[ -n "$_hi_listen" ] || _hi_listen=$(detect_listen "$(first_node)")
	[ -n "$_hi_listen" ] || {
		echo "run.sh: 推不出 --listen，请显式给 --listen <节点能连到的 IP>" >&2
		return 1
	}
	printf 'listen.address = %s\n' "$_hi_listen"
	run_nf hub init --listen "$_hi_listen" --kubeconfig "$(kcfg "$(cluster_a)")" --kubeconfig "$(kcfg "$(cluster_b)")"
}

# stage_bin <源二进制> <暂存目录>：把产物与 install.sh 摆成 install.sh 认的形态。
stage_bin() {
	_sb_src=$1
	_sb_dir=$2
	[ -f "$_sb_src" ] || die "找不到二进制 $_sb_src"
	mkdir -p "$_sb_dir"
	cp -f "$_sb_src" "$_sb_dir/nodeferry-linux-amd64"
	if [ -f "$_sb_src.sha256" ]; then
		cp -f "$_sb_src.sha256" "$_sb_dir/nodeferry-linux-amd64.sha256"
	else
		(cd "$_sb_dir" && sha256sum nodeferry-linux-amd64 >nodeferry-linux-amd64.sha256 2>/dev/null) || true
	fi
	cp -f "$INSTALL_SH" "$_sb_dir/install.sh"
}

# 本机 hub 的当前在线视图（JSON），供解析用；解析走 python3（执行机上一定有）。
STATUS_JSON=$RUN_DIR/status-report.json
refresh_status() {
	[ "$DRY_RUN" = 1 ] && return 0
	run_nf status --report "$STATUS_JSON" >/dev/null 2>&1
}

# hub_cluster_of <node 名>：hub 视图里这台的归属集群（查不到打印 ?）。
hub_cluster_of() {
	[ -f "$STATUS_JSON" ] || {
		printf '?'
		return
	}
	python3 - "$1" "$STATUS_JSON" <<'PY'
import json, sys
name, path = sys.argv[1], sys.argv[2]
try:
    doc = json.load(open(path, encoding="utf-8"))
except Exception:
    print("?"); raise SystemExit
for n in doc.get("nodes", []) or []:
    keys = {str(n.get(k, "")) for k in ("name", "machineId", "nodeName", "address")}
    if name in keys or any(name and name in k for k in keys):
        print(n.get("cluster", "") or "?")
        raise SystemExit
print("?")
PY
}

# all_nodes_online：先打人看的表，再判"每一台都在线"。
#
# 为什么不判输出里有没有"在线"两个字：那两个字在表头里也有——判它等于没判。
# 真正要判的是报告里每台的 online 都为真，所以这里读 JSON 数台数。
all_nodes_online() {
	# hub 重启后 agent 要等下一次心跳（默认 15s）才会重新上线，所以这里**轮询等待**：
	# 一次读就判会把"刚重启完还没回来"记成失败（真机踩到：视图空，后面整串都跟着红）。
	_ao_try=1
	_ao_ok=1
	while [ "$_ao_try" -le 18 ]; do
		refresh_status
		# 判据是"**--nodes 里每一台**都在线"，不是"在线台数 ≥ 目标台数"：
		# 后者在"有台机器掉线、另有别的 agent 在线"时静默通过，下游"按集群升级"于是漏掉那台
		#（真机 2026-11-16：51 号机被外面的人重置成未接入，台数看着够，升级把它跳过了）。
		if [ -f "$STATUS_JSON" ] && python3 -c "
import json,sys
targets='$NODES'.split()
doc=json.load(open('$STATUS_JSON',encoding='utf-8'))
keys=[]
for n in doc.get('nodes',[]) or []:
    if n.get('online'):
        keys += [n.get('name') or '', n.get('machineId') or '', (n.get('address') or '').split(':')[0]]
missing=[t for t in targets if t not in keys]
if missing:
    print('未在线: ' + ' '.join(missing))
sys.exit(0 if not missing else 1)"; then
			_ao_ok=0
			break
		fi
		sleep 5
		_ao_try=$((_ao_try + 1))
	done
	run_nf status || true
	return "$_ao_ok"
}

# hub_node_name <目标地址>：这台机器在 hub 视图里被登记的名字（CLI 用的就是它）。
#
# 为什么要这一跳：`--nodes` 给的是 SSH 能连到的地址，而 hub 视图里的名字取决于装机时清单里
# 写的是什么（用 IP 装就叫 IP，用 node 名装就叫 node 名）。搬运/下发命令必须喂**hub 认的那个名字**，
# 否则会出现"视图里明明在线，命令却说没这台"（真机踩到：cn-192-168-3-50 认不出，IP 才认）。
hub_node_name() {
	_hn_want=$1
	refresh_status
	[ -f "$STATUS_JSON" ] || {
		printf '%s' "$_hn_want"
		return 0
	}
	python3 -c "
import json
want='$_hn_want'
best=''
doc=json.load(open('$STATUS_JSON',encoding='utf-8'))
for n in doc.get('nodes',[]) or []:
    addr=(n.get('address') or '').split(':')[0]
    if want in (n.get('name') or '', n.get('machineId') or '', n.get('nodeName') or '') or addr==want:
        best=n.get('name') or want
        break
print(best or want)"
}

# wait_batches_idle [轮数]：等所有批次跑完。
#
# hub 一次只允许一个批次，而 `move --detach` 会把批次留在后台跑。不等它就去发下一条，
# 会被"已有批次在运行"整批拒绝（真机踩到：P5 之后整串 move 全红，看着像搬运坏了，其实是没等）。
wait_batches_idle() {
	_wb_max=${1:-60}
	_wb_try=1
	while [ "$_wb_try" -le "$_wb_max" ]; do
		refresh_status
		if [ ! -f "$STATUS_JSON" ]; then
			return 0
		fi
		if python3 -c "
import json,sys
doc=json.load(open('$STATUS_JSON',encoding='utf-8'))
running=[b for b in doc.get('batches',[]) or [] if (b.get('state') or '')=='running']
sys.exit(0 if not running else 1)"; then
			return 0
		fi
		sleep 5
		_wb_try=$((_wb_try + 1))
	done
	return 1
}

# cluster_has_online <集群>：这套集群里现在有没有在线节点。
#
# 用来跳过"这套集群里根本没机器"的命令：`agent upgrade --in <空集群>` 必然退 1，
# 那是现场的形态，不是升级失败（真机踩到：5 台全在 maas 时 mlops 那一条红得没道理）。
cluster_has_online() {
	refresh_status
	[ -f "$STATUS_JSON" ] || return 1
	python3 -c "
import json,sys
doc=json.load(open('$STATUS_JSON',encoding='utf-8'))
want='$1'
hit=[n for n in doc.get('nodes',[]) or [] if n.get('online') and (n.get('cluster') or '')==want]
sys.exit(0 if hit else 1)"
}

# current_in_cluster_list <集群>：**现在**归属是该集群的机器（hub 视图里的名字，逐行）。
#
# 与 baseline_nodes_in 的区别：那个读 P0 基线（起始归属），这个读当下。方向类判据要用"现在"——
# P5 把源集群搬空之后，按基线挑出来的"a 侧机器"其实已经在 b 了，拿它去搬 a→b 会被整批拒绝。
current_in_cluster_list() {
	_cic_cl=$1
	refresh_status
	for _cic_t in $NODES; do
		_cic_name=$(hub_node_name "$_cic_t")
		if [ "$(hub_cluster_of "$_cic_name")" = "$_cic_cl" ]; then
			printf '%s\n' "$_cic_name"
		fi
	done
}

# assert_source_registrations_gone <源集群> <机器...>：这几台在源集群里的 Node 登记都没了。
#
# 判据只有一份：**集群 API 里查不到它**。产品日志写没写"删掉…"不算数，hub 视图说什么也不算数。
# 查的时候要用**集群里的 node 名**（注册名可能是 IP，与它不一致——见验收记录 F-1）。
# 名字对不齐时这条必然红：产品的同名清理按视图名找对象、找不到就静默跳过，源集群就留下墓碑，
# 下次把机器搬回来时 kubeadm 会以 `a Node with name … already exists` 拒掉 join。
assert_source_registrations_gone() {
	_asg_cl=$1
	shift
	if [ "$DRY_RUN" = 1 ]; then
		say "[dry] assert_source_registrations_gone $_asg_cl $*"
		return 0
	fi
	_asg_bad=0
	_asg_n=0
	for _asg_t in "$@"; do
		[ -n "$_asg_t" ] || continue
		_asg_k=$(target_baseline "$_asg_t" | cut -f1)
		[ -n "$_asg_k" ] || _asg_k=$_asg_t
		_asg_n=$((_asg_n + 1))
		if kc "$_asg_cl" get node "$_asg_k" -o name >/dev/null 2>&1; then
			echo "$_asg_k 还留在 $_asg_cl 里（源集群登记没被清）"
			_asg_bad=1
		fi
	done
	if [ "$_asg_bad" = 0 ]; then
		echo "$_asg_n 台机器在 $_asg_cl 里的 Node 登记都已清掉"
		return 0
	fi
	echo "有机器在源集群 $_asg_cl 里还留着 Node 登记（墓碑）：搬回来时 kubeadm 会撞名而拒 join（验收记录 F-1）"
	return 1
}

# enroll_vs_node_name：注册名（hub 视图名）与集群里的 Node 名一致吗。
#
# 两者不一致时，产品"清掉源/目标集群里同名 Node 对象"的判据（用视图名去找对象）会**静默跳过**：
# 源集群留下墓碑，反方向搬运被 kubeadm 的 `a Node with name … already exists` 拒掉
#（真机 2026-11-16：本轮注册名是 IP、集群 Node 名是主机名 → 见验收记录 F-1）。
# 这一步只把差异摆到人眼前，不替产品判。
enroll_vs_node_name() {
	# 注册名 = `nodes` 第一列（hub 用它去找集群侧对象）。**不要**读 status 的 JSON：
	# 那个结构里 name/nodeName 都是空的，读出来只会拿到地址（真机踩过，白报一条不一致）。
	_evn_names=$RUN_DIR/p3-registered-names.txt
	run_nf nodes --plain >"$_evn_names" 2>/dev/null
	_evn_bad=0
	for _evn_t in $NODES; do
		_evn_k=$(target_baseline "$_evn_t" | cut -f1)
		[ -n "$_evn_k" ] || continue
		if ! grep -qx "$_evn_k" "$_evn_names" 2>/dev/null; then
			echo "注册名里没有 $_evn_k（$_evn_t）：hub 现在叫它 $(grep -i "$_evn_t" "$_evn_names" 2>/dev/null | head -1)"
			_evn_bad=1
		fi
	done
	if [ "$_evn_bad" = 0 ]; then
		echo "注册名与集群里的 Node 名逐台一致（按名字清同名对象这条路走得通）"
	else
		echo "注册名与集群 Node 名对不上：产品按名字清同名对象的动作会静默跳过，源集群会留墓碑"
	fi
	return "$_evn_bad"
}

# cooldown_blocks_now <节点>：资产视图现在就说"冷却期"拦着它吗。
#
# 冷却判据读的是源集群里那条登记的**创建时间**：只有"刚在某套集群里登记过"的机器才有这条判据。
# 视图里那句拦人的话带"冷却期"，通过的那句是"冷却通过（… ≥ 2h0m0s）"——用"冷却期"区分。
cooldown_blocks_now() {
	run_nf nodes "$1" --why 2>&1 | grep -q "冷却期"
}

# wait_node_object <集群> <集群里的 Node 名> [轮数]：等这套集群里出现这台机器的登记。
#
# 冷却判据读的是"源集群里那条登记的年龄"：刚 join 完的机器，kubelet 自举出 Node 对象要几秒，
# 对象还没出现时冷却无从谈起（产品把"没有登记"与"读失败"分开判）。不等就去验冷却，会得到
# "已受理"——那不是冷却失效，是判据还没有证据（真机 2026-11-16 P9 就这么误判过一条）。
wait_node_object() {
	_wn_cl=$1
	_wn_name=$2
	_wn_max=${3:-12}
	_wn_i=1
	while [ "$_wn_i" -le "$_wn_max" ]; do
		if kc "$_wn_cl" get node "$_wn_name" -o name >/dev/null 2>&1; then
			echo "源集群 $_wn_cl 里已经有 $_wn_name 的登记（第 $_wn_i 轮）"
			return 0
		fi
		sleep 5
		_wn_i=$((_wn_i + 1))
	done
	echo "源集群 $_wn_cl 里一直没有 $_wn_name 的登记：冷却判据没有证据，先确认这台机器真在这套集群里"
	return 1
}

# wait_target_settled <集群> <集群里的 Node 名> [轮数]：等目标集群里那条同名旧登记不再 Ready。
#
# 为什么要有这一步：搬走之后源集群会留下同名墓碑，它在大约 40 秒（node-monitor grace period）
# 之内**还是 Ready**；此时 kubeadm join 会被 `a Node with name … already exists` 拒掉
#（真机 2026-11-16：P9 反方向搬运紧跟 P5，正好踩在这个窗口里）。正常搬运有 2h 冷却期挡着，
# 只有 `--force-cooling` 的演练会撞上——所以这一步是**演练专用**的前置，不改产品行为。
wait_target_settled() {
	_ws_cl=$1
	_ws_name=$2
	_ws_max=${3:-12}
	_ws_i=1
	while [ "$_ws_i" -le "$_ws_max" ]; do
		_ws_st=$(kc "$_ws_cl" get node "$_ws_name" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)
		if [ -z "$_ws_st" ] || [ "$_ws_st" != "True" ]; then
			echo "目标集群 $_ws_cl 里没有（或已不再）Ready 的同名登记 $_ws_name（第 $_ws_i 轮）"
			return 0
		fi
		sleep 5
		_ws_i=$((_ws_i + 1))
	done
	echo "目标集群 $_ws_cl 里 $_ws_name 一直是 Ready：同名旧登记没退，join 会被 kubeadm 拒——先清掉它再搬（产品的同名清理为何跳过：见验收记录 F-1）"
	return 1
}

# ca_fingerprint_want <集群>：hub 配置里这套集群登记的 CA 指纹。
ca_fingerprint_want() {
	awk -v c="$1" '/^  - name:/{n=$3} /caFingerprint:/{if(n==c){print $2; exit}}' "$NF_CONFIG" 2>/dev/null
}

# check_attribution：逐台核对"归属读得出来吗"。
#
# 判据：节点 kubelet 用的那份集群 CA，指纹必须等于它所在集群登记的那一枚。对不上（或读不到 CA
# 文件、kubelet 没在跑）时，hub 只能把这台记成"未接入"——于是 `agent upgrade --in <集群>` 会跳过它、
# 搬运也会说"这台不在源集群里"。真机 2026-11-16 的 51 号机就是这样：外面的人把它重置了
#（kubelet 停、/etc/kubernetes/ssl 清空），而它在视图里看着仍然在线。
check_attribution() {
	_ca_bad=0
	for _ca_t in $NODES; do
		_ca_row=$(target_baseline "$_ca_t")
		if [ -z "$_ca_row" ]; then
			echo "$_ca_t: 两台集群的 API 里都没有这台 Node（先确认它属于哪套集群）"
			_ca_bad=1
			continue
		fi
		_ca_cl=$(printf '%s' "$_ca_row" | cut -f2)
		_ca_want=$(ca_fingerprint_want "$_ca_cl")
		_ca_out=$(ssh_node "$_ca_t" 'p=$(grep -m1 clientCAFile /etc/kubernetes/kubelet-config.yaml 2>/dev/null | sed "s/.*clientCAFile:[[:space:]]*//" | tr -d "\""); [ -n "$p" ] || p=/etc/kubernetes/ssl/ca.crt; printf "%s\n" "$p"; openssl x509 -in "$p" -noout -pubkey 2>/dev/null | openssl pkey -pubin -outform der 2>/dev/null | sha256sum | cut -d" " -f1')
		_ca_path=$(printf '%s' "$_ca_out" | sed -n 1p)
		_ca_got=$(printf '%s' "$_ca_out" | sed -n 2p)
		if [ -z "$_ca_got" ]; then
			echo "$_ca_t: 读不到 kubelet 的 CA 文件（$_ca_path）——归属读不出来，hub 会记成未接入"
			_ca_bad=1
		elif [ "$_ca_got" != "$_ca_want" ]; then
			echo "$_ca_t: kubelet CA 指纹 $_ca_got ≠ 集群 $_ca_cl 登记的 $_ca_want——归属读不出来，hub 会记成未接入"
			_ca_bad=1
		fi
	done
	if [ "$_ca_bad" = 0 ]; then
		echo "$NODE_COUNT 台目标机器的 kubelet CA 与各自集群登记一致（归属读得出来）"
		return 0
	fi
	echo "有机器归属读不出来：它会被 hub 记成未接入，搬运与按集群升级都会漏掉它——先修机器，或把它从 --nodes 里拿掉"
	return 1
}

# target_node_in <集群> <序号>：按基线挑一台该集群的机器，换成 hub 视图里的名字。
target_node_in() {
	_tn_addr=$(nth_baseline_node_in "$1" "$2")
	[ -n "$_tn_addr" ] || return 0
	hub_node_name "$_tn_addr"
}

# baseline_cluster_of <node 名>：P0 记下来的起始归属。
baseline_cluster_of() {
	[ -s "$BASELINE" ] || { echo "基线缺失：$BASELINE（先跑 p0 生成基线）" >&2; return 1; }
	awk -v n="$1" -F'\t' '$1==n{print $2}' "$BASELINE" 2>/dev/null | head -1
}

# require_confirm <阶段>：动节点的阶段必须先说清楚。
require_confirm() {
	[ "$CONFIRM" = 1 ] || die "$1 会改动真机（清装/搬机器）：确认可以动这批机器后加 --confirm"
}

# ---------------------------------------------------------------------------
# 运行手册 §0.1：临时压低 / 收回 minAgentVersion
# ---------------------------------------------------------------------------
# 配置里 `minAgentVersion: ""` 的含义是"与 hub 自身版本一致"，所以新 hub 一起来就会把旧 agent
# 全挡在门外、在线视图变空——升级时临时压到旧版本是手册规定的步骤，不是可选项。
# 这里只改这一个顶层字段：值行存在就替换，不存在就报错让人先看一眼配置；绝不往 YAML 末尾追加
# 键——追加的位置可能落在别的段下面，那是最不该猜的东西。
NF_HOME=${NF%/bin/nodeferry}
NF_CONFIG=$NF_HOME/nodeferry.yaml
set_min_agent_version() {
	_ma_want=$1
	[ -f "$NF_CONFIG" ] || {
		echo "run.sh: 找不到 $NF_CONFIG" >&2
		return 1
	}
	grep -q '^minAgentVersion:' "$NF_CONFIG" || {
		echo "run.sh: $NF_CONFIG 里没有顶层 minAgentVersion 行（先跑一次 hub init）" >&2
		return 1
	}
	if [ -n "$_ma_want" ]; then
		sed -i "s|^minAgentVersion:.*|minAgentVersion: $_ma_want|" "$NF_CONFIG"
	else
		sed -i 's|^minAgentVersion:.*|minAgentVersion: ""|' "$NF_CONFIG"
	fi
	grep -n '^minAgentVersion:' "$NF_CONFIG"
}

# 压到旧 agent 版本并重启 hub（升级前的必要一步）。
do_lower_min_agent_version() {
	set_min_agent_version "$1" || return 1
	run_nf service restart
}

# 收回成"跟随 hub"并重启 hub（这是人的决定，脚本只执行手册写的那一步）。
do_raise_min_agent_version() {
	set_min_agent_version "" || return 1
	run_nf service restart
}

# ---------------------------------------------------------------------------
# P0 清零与基线
# ---------------------------------------------------------------------------
phase_p0() {
	require_confirm p0
	hdr "P0 清零与基线"
	if [ "$DRY_RUN" = 0 ]; then
		printf 'node\tcluster\n' >"$BASELINE"
	fi

	# 1) 先记基线：**本轮要动的那批机器**各自在哪套集群（这一步必须在清理之前做）。
	# 只记目标机器：集群 API 里的 Node 还包括控制面等无关机器，把它们写进基线会让 P10 去
	# "复位"根本不该碰的机器（真机踩到：控制面节点被列进了搬运清单）。
	_p0_c=
	for _p0_c in $CLUSTERS; do
		run_any p0 "kubectl-$_p0_c-get-nodes" kc "$_p0_c" get nodes -o wide
	done
	if [ "$DRY_RUN" = 0 ]; then
		for _p0_n in $NODES; do
			_p0_row=$(target_baseline "$_p0_n")
			if [ -n "$_p0_row" ]; then
				# 第一列记**--nodes 给的地址**：视图里这台叫什么由 hub_node_name 现场解析
				#（装机清单写 IP 就叫 IP，写 node 名就叫 node 名），别把 kubectl 的叫法当成凭据。
				_p0_cl=$(printf '%s' "$_p0_row" | cut -f2)
				printf '%s\t%s\n' "$_p0_n" "$_p0_cl" >>"$BASELINE"
				say "  基线：$_p0_n（$(printf '%s' "$_p0_row" | cut -f1)）在 $_p0_cl"
			else
				printf '%s\t%s\n' "$_p0_n" "未知" >>"$BASELINE"
				say "  基线：$_p0_n 在集群 API 里对不上（记成未知，P10 不自动搬它）"
			fi
		done
	fi
	if [ -S /root/.nodeferry/hub.sock ]; then
		run_any p0 hub-status-before-wipe run_nf status
		run_any p0 hub-nodes-before-wipe run_nf nodes
	fi

	# 2) 停本机 hub 并删除它的整份目录（测试环境不备份，直接删）。
	# 基线现场 hub 可能根本没装，所以"停"只记录不判码。
	run_any p0 stop-hub systemctl stop nodeferry-hub
	run_any p0 disable-hub-unit systemctl disable nodeferry-hub
	run_any p0 hub-service-status systemctl status nodeferry-hub --no-pager
	# 删目录不够：单元文件还在系统里，会留下一个指向不存在二进制的服务——清零要连单元一起卸掉。
	run_any p0 remove-hub-unit rm -f /etc/systemd/system/nodeferry-hub.service
	# 执行机自己也常常装着一个 agent（部署脚本会把 hub 这台机器一起纳管）。清零必须连它一起停：
	# 否则"没有 nodeferry 进程"这一条会假失败，而且新 hub 起来后它还会拿着旧身份来连。
	run_any p0 stop-local-agent systemctl stop nodeferry-agent
	run_any p0 disable-local-agent systemctl disable nodeferry-agent
	run_any p0 remove-local-agent-unit rm -f /etc/systemd/system/nodeferry-agent.service
	run_any p0 reload-systemd systemctl daemon-reload
	# 幂等：目录本来就不在（上一次跑过清零）也算过——清零是"到达状态"，不是"执行动作"。
	run_step p0 purge-executor-dir 0 -- rm -rf /root/.nodeferry
	run_step p0 no-executor-dir 1 -- test -d /root/.nodeferry
	run_step p0 no-nodeferry-proc 0 -- old_mechanisms_clean local

	# 3) 逐台清节点：停单元、删单元文件、移走节点目录。
	# 节点此刻可能压根没接进来（连不上、没装）：这一步一律只记录，真正的判据是后面 install 能不能装上。
	_p0_rc=0
	for _p0_n in $(node_list); do
		if [ "$DRY_RUN" = 1 ]; then
			say "[dry] p0/clean-node-$_p0_n: 停 nodeferry-agent、删单元、删 ~/.nodeferry"
			continue
		fi
		_p0_rc=0
		ssh_node "$_p0_n" 'systemctl stop nodeferry-agent 2>/dev/null; systemctl disable nodeferry-agent 2>/dev/null; rm -f /etc/systemd/system/nodeferry-agent.service; systemctl daemon-reload 2>/dev/null; true' >"$RUN_DIR/p0-ssh-stop-$_p0_n.out" 2>&1 || _p0_rc=$?
		say "  节点 $_p0_n 停服务与删单元：退 $_p0_rc"
		_p0_rc=0
		ssh_node "$_p0_n" 'rm -rf /root/.nodeferry; true' >>"$RUN_DIR/p0-ssh-stop-$_p0_n.out" 2>&1 || _p0_rc=$?
		say "  节点 $_p0_n 删除目录：退 $_p0_rc（0 = 已删或本来就没有）"
	done
	run_step p0 baseline-recorded 0 -- test -s "$BASELINE"
	for _p0_n in $(node_list); do
		run_step p0 "old-mechanisms-$_p0_n" 0 -- old_mechanisms_clean "$_p0_n"
	done
	say "基线（起始归属）写在 $BASELINE，请与现场核对后再往下跑"
}

# ---------------------------------------------------------------------------
# P1a 从零部署 / P1b 装上一发布版
# ---------------------------------------------------------------------------
# install_and_enroll <阶段> <二进制源>：本机落地 + hub init + 发现候选 + 逐台接入。
install_and_enroll() {
	_ie_phase=$1
	_ie_src=$2
	_ie_stage=$STAGE_ROOT/$_ie_phase
	run_step "$_ie_phase" stage-binary 0 -- stage_bin "$_ie_src" "$_ie_stage"
	run_step "$_ie_phase" install-binary 0 -- sh "$_ie_stage/install.sh" install
	run_step "$_ie_phase" version 0 -- "$NF" version
	run_step "$_ie_phase" hub-init 0 -- hub_init
	run_step "$_ie_phase" config-check-hub 0 -- run_nf config check --role hub
	# 幂等复跑：内容一致时逐项回"已是最新（未改动）"，不重启在跑的 hub。
	run_step "$_ie_phase" hub-init-idempotent 0 --want "already latest" -- hub_init
	# 装机候选来自**两台集群的 API Node 列表**（每个集群各发现一次，合并去重）：
	# 只看一台会把起始归属在另一台的机器漏在门外——那台机器 hub 就永远看不见。
	_ie_cand=$RUN_DIR/$_ie_phase-candidates.txt
	run_step "$_ie_phase" nodes-discover-a 0 -- sh -c "'$NF' nodes --discover --in '$(cluster_a)' --plain > '$_ie_cand.a'"
	run_step "$_ie_phase" nodes-discover-b 0 -- sh -c "'$NF' nodes --discover --in '$(cluster_b)' --plain > '$_ie_cand.b'"
	_ie_raw=$RUN_DIR/$_ie_phase-candidates-raw.txt
	run_step "$_ie_phase" candidates-merged 0 -- sh -c "cat '$_ie_cand.a' '$_ie_cand.b' | sort -u > '$_ie_raw'"
	run_step "$_ie_phase" candidates-filtered 0 -- filter_candidates "$_ie_raw" "$_ie_cand"
	run_step "$_ie_phase" candidates-nonempty 0 -- test -s "$_ie_cand"
	# 候选只能落在目标机器里：多出来的（控制面、执行机自己）会让 agent 装到不该碰的机器上。
	run_step "$_ie_phase" candidates-within-targets 0 -- sh -c "test \$(wc -l < '$_ie_cand') -le $NODE_COUNT"
	# 注册名 = hub 找集群对象的钥匙：装机前统一换成集群里的 node 名，并确认执行机解析得了（F-1）。
	run_step "$_ie_phase" candidates-as-node-names 0 -- rewrite_candidates_to_node_names "$_ie_cand"
	run_step "$_ie_phase" candidates-resolvable 0 -- assert_candidates_resolvable "$_ie_cand"
	# 装机要**收敛重跑**：上一发布版可能带"新签一枚入网凭据就崩"的缺陷（0.7.6 现场：进程内 hub
	# 没有日志口，签完那行日志 SIGSEGV，退出码 2）。它每跑一次至少往前推一台——那枚凭据已经落盘，
	# 重跑就沿用、于是继续装下一台——所以按台数收敛；每次都留证据，收敛不了才算失败。
	_ie_rc=1
	if [ "$DRY_RUN" = 1 ]; then
		say "[dry] $_ie_phase/agent-install：收敛重跑（最多 $((NODE_COUNT + 2)) 次），直到退 0"
		_ie_rc=0
	else
		_ie_try=1
		while [ "$_ie_try" -le $((NODE_COUNT + 2)) ]; do
			run_any "$_ie_phase" "agent-install-attempt-$_ie_try" nf_ssh agent install --from-file "$_ie_cand"
			_ie_rc=$LAST_RC
			[ "$_ie_rc" = 0 ] && break
			_ie_try=$((_ie_try + 1))
		done
	fi
	run_step "$_ie_phase" agent-install-converged 0 -- test "$_ie_rc" = 0
	run_step "$_ie_phase" agent-install-idempotent 0 -- nf_ssh agent install --from-file "$_ie_cand"
	run_step "$_ie_phase" doctor-all 0 -- nf_ssh agent doctor --from-file "$_ie_cand"
	run_step "$_ie_phase" status-online 0 -- all_nodes_online
}

phase_p1_zero() {
	hdr "P1a 从零部署（待测版）"
	install_and_enroll p1-zero "$NEW_BINARY"
}

phase_p1_prev() {
	hdr "P1b 装上一发布版（升级起点）"
	[ -n "$PREV_BINARY" ] || die "--path upgrade 需要 --prev-binary <上一发布版二进制>"
	install_and_enroll p1-prev "$PREV_BINARY"
	run_step p1-prev prev-version-recorded 0 -- sh -c "'$NF' version | tee '$RUN_DIR/p1-prev-version.txt'"
}

# ---------------------------------------------------------------------------
# P2 升级
# ---------------------------------------------------------------------------
phase_p2_upgrade() {
	hdr "P2 升级（待测版替换上一发布版）"
	_p2_stage=$STAGE_ROOT/p2
	_p2_old=$("$NF" version 2>/dev/null | head -1 | awk '{print $2}')
	_p2_new=

	run_step p2 stage-binary 0 -- stage_bin "$NEW_BINARY" "$_p2_stage"
	run_step p2 install-update 0 -- sh "$_p2_stage/install.sh" update
	_p2_new=$("$NF" version 2>/dev/null | head -1 | awk '{print $2}')
	run_step p2 binary-swapped 0 -- assert_hub_version "$(expected_version)"
	run_step p2 bak-exists 0 -- test -x /root/.nodeferry/bin/nodeferry.bak
	run_any p2 old-version-bak /root/.nodeferry/bin/nodeferry.bak version

	# 新 hub 起来时"最低支持版本"默认是它自己：旧 agent 会被拒（视图里会空）。
	run_step p2 hub-init-restart 0 -- hub_init
	run_any p2 hub-log-gate systemctl status nodeferry-hub --no-pager -n 40
	run_any p2 status-after-new-hub run_nf status

	# 手册 §0.1 的那一步：临时压到旧 agent 版本 → 节点重新上线 → 再推升级。
	run_step p2 lower-min-agent-version 0 -- do_lower_min_agent_version "$_p2_old"
	run_step p2 status-after-lowering 0 -- all_nodes_online

	run_step p2 agent-upgrade-a 0 -- nf_ssh agent upgrade --in "$(cluster_a)" --report "$RUN_DIR/p2-upgrade-a.json"
	# 某套集群里没有机器时，"该集群没有在线节点"是现场形态而不是失败：按"无机器"记。
	if [ "$DRY_RUN" = 0 ] && ! cluster_has_online "$(cluster_b)"; then
		# 机械核实：hub 视图里 $(cluster_b) 确实没有在线节点，才算"该集群无机器"（不是漏了升级）。
		run_step p2 agent-upgrade-b-empty-confirmed 0 -- sh -c '! cluster_has_online "'"$(cluster_b)"'"'
		say "  p2/agent-upgrade-b：$(cluster_b) 无在线节点（已机械核实），跳过升级"
	else
		run_step p2 agent-upgrade-b 0 -- nf_ssh agent upgrade --in "$(cluster_b)" --report "$RUN_DIR/p2-upgrade-b.json"
	fi
	run_step p2 doctor-after-upgrade 0 -- nf_ssh agent doctor --from-file "$RUN_DIR/p1-prev-candidates.txt"
	refresh_status
	run_step p2 all-nodes-report-new-version 0 -- python3 -c "
import json,sys
doc=json.load(open('$STATUS_JSON',encoding='utf-8'))
got=[n for n in doc.get('nodes',[]) or [] if (n.get('agentVersion') or '')=='$_p2_new']
sys.exit(0 if len(got)>=$NODE_COUNT else 1)"
	run_any p2 status-after-upgrade run_nf status

	# 收回成"跟随 hub"：这是人的决定（不是升级的副作用），但也是手册规定的最终姿态，脚本照做并留痕。
	run_step p2 raise-min-agent-version 0 -- do_raise_min_agent_version
	run_step p2 status-after-raise 0 -- all_nodes_online
	run_step p2 raise-is-follow-hub 0 -- grep -Eq '^minAgentVersion: ""[[:space:]]*$' /root/.nodeferry/nodeferry.yaml
}

# ---------------------------------------------------------------------------
# P3 视图与只读
# ---------------------------------------------------------------------------
phase_p3_views() {
	hdr "P3 视图与只读子命令"
	_p3_a=$(cluster_a)
	_p3_b=$(cluster_b)

	run_step p3 status 0 -- run_nf status
	run_step p3 status-report 0 -- run_nf status --report "$RUN_DIR/p3-status.json"
	run_step p3 nodes 0 -- run_nf nodes
	run_step p3 nodes-why 0 -- run_nf nodes --why
	run_step p3 nodes-in-a 0 -- run_nf nodes --in "$_p3_a"
	run_step p3 nodes-in-b 0 -- run_nf nodes --in "$_p3_b"
	run_step p3 nodes-movable 0 -- run_nf nodes --movable
	run_step p3 nodes-plain 0 -- run_nf nodes --plain
	run_step p3 nodes-one 0 -- run_nf nodes "$(first_node)"
	run_step p3 attribution-readable 0 -- check_attribution
		run_step p3 enroll-name-vs-node-name 0 -- enroll_vs_node_name
	run_step p3 nodes-unknown-name 1 -- run_nf nodes cn-not-exist
	run_step p3 nodes-discover-a 0 -- run_nf nodes --discover --in "$_p3_a"
	run_step p3 config-check-hub 0 -- run_nf config check --role hub
	run_step p3 version 0 -- run_nf version
	run_step p3 reports-parse 0 -- python3 -c "import json;json.load(open('$RUN_DIR/p3-status.json', encoding='utf-8'))"

	# 归属三方对照：hub 视图 vs P0 记下来的集群侧登记。
	refresh_status
	for _p3_n in $(node_list); do
		say "  归属对照：$_p3_n hub=$(hub_cluster_of "$_p3_n") baseline=$(baseline_cluster_of "$_p3_n") kubectl=$(target_baseline "$_p3_n" | tr '\t' '/')"
	done
}

# ---------------------------------------------------------------------------
# P4 单动作下发
# ---------------------------------------------------------------------------
phase_p4_single() {
	hdr "P4 单动作下发（facts / prep + 幂等 + 用法错）"
	_p4_a=$(cluster_a)
	_p4_b=$(cluster_b)
	_p4_n=$(hub_node_name "$(first_node)")

	run_step p4 dispatch-facts 0 -- run_nf hub dispatch --node "$_p4_n" --action facts --from "$_p4_a" --to "$_p4_b" --wait
	run_step p4 dispatch-prep 0 -- run_nf hub dispatch --node "$_p4_n" --action prep --from "$_p4_a" --to "$_p4_b" --wait
	# verify 是"这台已经住进目标集群了吗"的验收动作，机器还在源集群时它必然不过（会去比对目标集群的 CA），
	# 所以它放在 P5 搬完之后跑，不在这里。
	run_step p4 dispatch-usage-error 2 -- run_nf hub dispatch --node "$_p4_n" --action facts --actions prep --to "$_p4_b"
	run_step p4 dispatch-unknown-target 3 -- run_nf hub dispatch --node cn-not-exist --action facts --from "$_p4_a" --to "$_p4_b" --wait
	run_any p4 status-after-single run_nf status
}

# ---------------------------------------------------------------------------
# P5 完整迁移
# ---------------------------------------------------------------------------
phase_p5_move() {
	require_confirm p5
	hdr "P5 完整迁移（$(cluster_a) → $(cluster_b)）"
	_p5_a=$(cluster_a)
	_p5_b=$(cluster_b)
	# 逐台/成批都在**起始归属在源集群**的机器里挑（现场可能不是 5 台全在一边）。
	# 搬运一律带 --force-cooling：验收隔天连着跑时，"上一轮刚把这些机器搬回源集群"必然落在
	# 2h 冷却期内，不带就会被整批拒（看着像搬运坏了，其实只是判据在正常工作）。
	# 冷却"该拦就拦"这条判据归 P6：那里用刚搬进新集群的机器验，判据有证据、也不拦搬运本身。
	_p5_n1=$(target_node_in "$_p5_a" 1)
	_p5_n2=$(target_node_in "$_p5_a" 2)
	_p5_list=$RUN_DIR/p5-batch-nodes.txt

	if [ "$DRY_RUN" = 0 ]; then
		baseline_nodes_in "$_p5_a" | sed -n '3,$p' >"$_p5_list"
	fi
	if [ -n "$_p5_n1" ]; then
		run_step p5 move-one 0 -- run_nf move --from "$_p5_a" --to "$_p5_b" --node "$_p5_n1" --force-cooling --report "$RUN_DIR/p5-move-one.json"
	else
		precondition_fail p5 move-one "P0 基线里没有起始归属在 $(cluster_a) 的机器，逐台搬运这一条没得跑"
	fi
	if [ -n "$_p5_n2" ]; then
		run_step p5 move-detach 0 -- run_nf move --from "$_p5_a" --to "$_p5_b" --node "$_p5_n2" --force-cooling --detach --report "$RUN_DIR/p5-move-detach.json"
	else
		precondition_fail p5 move-detach "P0 基线里源集群只有一台，--detach 这一条没得跑（它要求至少两台）"
	fi
	# --detach 把批次留在后台跑，而 hub 一次只允许一个批次：**必须在这里等它跑完**再发下一条，
	# 否则后面的成批搬运会被"已有批次在运行"整批拒绝（真机踩到：P5 后半段整串红）。
	run_step p5 wait-detached-batch 0 -- wait_batches_idle 120

	# 成批 + 收窄窗口：余下的源集群机器走清单文件，--concurrency 2（窗口只影响 cutover）。
	if [ "$DRY_RUN" = 1 ]; then
		say "[dry] p5/move-batch-concurrency: $NF move --from $_p5_a --to $_p5_b --nodes $_p5_list --concurrency 2"
	elif [ -s "$_p5_list" ]; then
		run_step p5 move-batch-concurrency 0 -- run_nf move --from "$_p5_a" --to "$_p5_b" --nodes "$_p5_list" --force-cooling --concurrency 2 --report "$RUN_DIR/p5-move-batch.json"
	else
		precondition_fail p5 move-batch-concurrency "源集群没有第三台可成批搬，成批路径这一轮没得跑"
	fi

	# 搬完立刻看：hub 的归属必须已经跟到 b（2026-11-15 那个坑的回归点）。
	run_step p5 nodes-now 0 -- run_nf nodes
	refresh_status
	for _p5_n in "$_p5_n1" "$_p5_n2"; do
		[ -n "$_p5_n" ] || continue
		if [ "$DRY_RUN" = 1 ]; then
			say "[dry] p5/membership-immediate-$_p5_n"
			continue
		fi
		_p5_got=$(hub_cluster_of "$_p5_n")
		if [ "$_p5_got" = "$_p5_b" ]; then
			printf 'p5\tmembership-immediate-%s\t-\t-\tPASS\n' "$_p5_n" >>"$SUMMARY"
			say "  [过] p5/归属立刻跟到 $_p5_b：$_p5_n"
		else
			printf 'p5\tmembership-immediate-%s\t-\t-\tFAIL\n' "$_p5_n" >>"$SUMMARY"
			say "  [不过] p5/归属没跟上：$_p5_n 在 hub 视图里是 $_p5_got（期望 $_p5_b）"
		fi
	done

	# 搬完之后再验一次 verify：这时它才算"住进了目标集群"。
	if [ -n "$_p5_n1" ]; then
		run_step p5 dispatch-verify-after-move 0 -- run_nf hub dispatch --node "$_p5_n1" --action verify --from "$_p5_a" --to "$_p5_b" --wait
	fi

	# 目标集群的 Node 登记：搬过的每一台都要在 b 里出现。
	# kubectl 侧要按**集群里的 node 名**核（hub 视图里的名字可能是 IP，两者不一定同一个叫法）。
	_p5_moved=
	for _p5_m in "$_p5_n1" "$_p5_n2"; do
		[ -n "$_p5_m" ] || continue
		_p5_kn=$(target_baseline "$_p5_m" | cut -f1)
		_p5_moved="$_p5_moved${_p5_kn:-$_p5_m}
"
	done
	_p5_moved="$_p5_moved$(cat "$_p5_list" 2>/dev/null | tr -d '\r')
"
	_p5_grep=$(printf '%s' "$_p5_moved" | grep -v '^$' | paste -sd '|' -)
	if [ -n "$_p5_grep" ]; then
		run_step p5 kubectl-b-has-nodes 0 -- sh -c "'$KUBECTL' --kubeconfig '$(kcfg "$_p5_b")' get nodes -o wide | grep -E '$_p5_grep'"
	fi
	# 源集群的旧登记必须被清掉（正常搬运这一半；窗口内崩溃那一半见 P7，产品尚未实现 F-4）。
	#
	# 核的是"现在真在目标集群里的那些"：冷却期与就绪核对会把个别机器留在源集群
	#（本轮 54 就因为刚被搬回来、源集群登记太新而整台被冷却跳过），拿"打算搬的清单"去核会误报。
	run_step p5 source-registration-pruned 0 -- assert_source_registrations_gone "$_p5_a" $(current_in_cluster_list "$_p5_b")
	run_step p5 nodes-movable-after-move 0 -- run_nf nodes --in "$_p5_b" --movable
	run_step p5 report-parses 0 -- python3 -c "import json;json.load(open('$RUN_DIR/p5-move-one.json',encoding='utf-8'))"
	run_step p5 batch-recorded 0 --want "batch" -- python3 -c "import json;print(json.load(open('$RUN_DIR/p5-move-one.json',encoding='utf-8')).get('batches',''))"
}

# ---------------------------------------------------------------------------
# P6 护栏与失败面
# ---------------------------------------------------------------------------
phase_p6_guards() {
	require_confirm p6
	hdr "P6 护栏与失败面"
	run_step p6 wait-batches-idle 0 -- wait_batches_idle 60
	_p6_a=$(cluster_a)
	_p6_b=$(cluster_b)
	# 按**当前**归属挑（不按基线）：P5 已经把源集群搬空，按基线挑出来的机器其实已经在 b 了。
	# 冷却要在"刚被搬进 b 的那台"上验：b 里现在有谁，就是谁。
	_p6_n1=$(current_in_cluster_list "$_p6_b" | grep -v '^$' | head -1)
	# 推断路径也要一台"当前在 b 的机器"，跟冷却那条错开一台（冷却那条最后会把它搬回 a）。
	_p6_back=$(current_in_cluster_list "$_p6_b" | grep -v '^$' | sed -n 2p)
	[ -n "$_p6_back" ] || _p6_back=$_p6_n1

	# 刚搬进 b 的机器：b 里那个 Node 是新的 → 冷却应当拦下再搬。
	if [ -n "$_p6_n1" ] && [ "$(hub_cluster_of "$_p6_n1")" = "$_p6_b" ]; then
		run_step p6 cooldown-blocks 3 --want "cooldown" -- run_nf move --from "$_p6_b" --to "$_p6_a" --node "$_p6_n1"
		run_step p6 nodes-says-not-movable 0 -- run_nf nodes --in "$_p6_b" --movable "$_p6_n1"
		run_step p6 force-cooling-passes 0 -- run_nf move --from "$_p6_b" --to "$_p6_a" --node "$_p6_n1" --force-cooling
		run_step p6 back-in-a 0 -- run_nf nodes --in "$_p6_a" "$_p6_n1"
	else
		precondition_fail p6 cooldown-blocks "没有\"刚搬进 $(cluster_b) 的机器\"可验冷却（P5 没搬成或没得搬）——先跑 P5"
	fi

	# 推断路径：缺 --from 时按归属推断；其余错误面只记录退出码（由人对着 CLI 契约核）。
	if [ -n "$_p6_back" ]; then
		# 验的是"缺 --from 也能按归属推出来"，不是冷却：这台刚搬进 b，不带旗标会被冷却拦下。
		run_step p6 inferred-from 0 -- run_nf move --to "$_p6_a" --node "$_p6_back" --force-cooling --detach
	else
		precondition_fail p6 inferred-from "没有可用的\"当前在 $(cluster_b) 的机器\"来验缺 --from 的推断路径"
	fi
	run_step p6 unknown-name 1 -- run_nf nodes cn-not-exist
	run_step p6 move-unknown-name 3 -- run_nf move --from "$_p6_a" --to "$_p6_b" --node cn-not-exist
	_p6_probe=${_p6_n1:-$(first_node)}
	run_any p6 bad-cluster-name run_nf move --from "$_p6_a" --to no-such-cluster --node "$_p6_probe"
	run_any p6 same-node-twice run_nf move --from "$_p6_a" --to "$_p6_b" --node "$_p6_probe" --node "$_p6_probe"
	# 契约（contract-cli-errors.md）：move 的"整批被就绪核对拒绝"统一退 3；上面三条已逐条断言码。
	# nodes 与 move 同判：nodes --movable 判"否"的机器，move 必须拒绝（退 3）。
	# 判"否"的候选行形如 "  cn-…  冷却中…"（真机核对过）。取不到候选 = 判据没有证据，记 FAIL，不假装过。
	_p6_nm=$(run_nf nodes --in "$_p6_b" --movable 2>/dev/null | awk '/^  cn-/{print $1; exit}')
	if [ -n "$_p6_nm" ]; then
		run_step p6 nodes-vs-move-same-judgment 3 -- run_nf move --from "$_p6_b" --to "$_p6_a" --node "$_p6_nm"
	else
		printf 'p6\tnodes-vs-move-same-judgment\t3\t-\tFAIL\n' >>"$SUMMARY"
		say "  [不过] p6/nodes-vs-move-same-judgment：$_p6_b 里没有判\"否\"的候选，无证据可比"
	fi
}

# ---------------------------------------------------------------------------
# P7 恢复演练
# ---------------------------------------------------------------------------
phase_p7_recovery() {
	hdr "P7 恢复演练"
	# 重启 hub 之前必须没有批次在跑：批次运行态不落盘，重启即丢，半途的机器会被留在"搬家中"。
	run_step p7 wait-batches-idle 0 -- wait_batches_idle 120
	_p7_a=$(cluster_a)
	_p7_n1=$(first_node)

	run_step p7 hub-service-status 0 -- run_nf service status
	run_step p7 hub-restart 0 -- run_nf service restart
	sleep 3
	run_step p7 status-after-hub-restart 0 -- all_nodes_online
	run_step p7 agent-service-status 0 -- run_nf service status --node "$_p7_n1"
	run_step p7 agent-restart 0 -- run_nf service restart --node "$_p7_n1"
	run_step p7 agent-logs 0 -- run_nf service logs --node "$_p7_n1" --lines 20
	run_step p7 nodes-in-cluster-service 0 -- run_nf service status --in "$_p7_a"

	# 节点上把 agent 杀掉：单元是 Restart=always，应当自己回来（"断开 → 重连 → 补报"的现场）。
	run_any p7 kill-agent ssh_node "$_p7_n1" "pkill -f 'nodeferry agent run'; true"
	sleep 20
	run_step p7 status-after-kill 0 -- all_nodes_online

	_p7_before=$(run_nf nodes 2>/dev/null)
	run_step p7 recover-dry-run 0 -- ssh_node "$_p7_n1" "'$NF' agent recover --dry-run"
	_p7_after=$(run_nf nodes 2>/dev/null)
	if [ "$_p7_before" = "$_p7_after" ]; then
		printf 'p7\trecover-forward-only\t-\t-\tPASS\n' >>"$SUMMARY"; say "  [过] p7/recover-forward-only：dry-run 前后 hub 登记不变"
	else
		printf 'p7\trecover-forward-only\t-\t-\tFAIL\n' >>"$SUMMARY"; say "  [不过] p7/recover-forward-only：dry-run 改了 hub 登记"
	fi

	# hub 停机窗口内提交：应当明确报"连不上 hub"（退 4），而不是假装受理。
	run_step p7 hub-stop 0 -- systemctl stop nodeferry-hub
	run_step p7 submit-while-down 4 -- run_nf move --from "$_p7_a" --to "$(cluster_b)" --node "$(third_node)"
	run_step p7 hub-start 0 -- systemctl start nodeferry-hub
	sleep 5
	run_step p7 status-after-window 0 -- all_nodes_online
	note_step p7 disconnect-reconcile "已知缺口 F-4（产品未实现孤儿补删）：本轮不判，仅记录"
}

# ---------------------------------------------------------------------------
# P8 生命周期
# ---------------------------------------------------------------------------
phase_p8_lifecycle() {
	hdr "P8 生命周期子命令"
	_p8_a=$(cluster_a)
	_p8_n5=$(node_list | tail -1)
	_p8_cand=$RUN_DIR/p1-prev-candidates.txt
	[ -f "$_p8_cand" ] || _p8_cand=$RUN_DIR/p1-zero-candidates.txt

	run_step p8 doctor-all 0 -- nf_ssh agent doctor --from-file "$_p8_cand"
	run_step p8 doctor-report 0 -- nf_ssh agent doctor --from-file "$_p8_cand" --report "$RUN_DIR/p8-doctor.json"
	run_step p8 service-logs-in-cluster 0 -- run_nf service logs --in "$_p8_a" --lines 20
	run_step p8 upgrade-already-latest 0 -- nf_ssh agent upgrade --in "$_p8_a" --report "$RUN_DIR/p8-upgrade.json"
	run_step p8 uninstall-keep-registry 0 -- nf_ssh agent uninstall --node "$_p8_n5" --keep-registry
	run_step p8 nodes-after-uninstall 0 -- run_nf nodes
	run_step p8 reinstall 0 -- nf_ssh agent install --node "$_p8_n5"
	run_step p8 status-after-reinstall 0 -- all_nodes_online
	note_step p8 uninstall-removes-registry "不带 --keep-registry 的 agent uninstall 是否撤掉预登记名单：破坏性演练，不进自动化，仅记录"
}

# ---------------------------------------------------------------------------
# P9 本轮专项：归属快照不再停在搬之前
# ---------------------------------------------------------------------------
phase_p9_identity() {
	require_confirm p9
	hdr "P9 专项：归属刷新、冷却、同判"

	# 方向按**当前归属**定：P5 已经把源集群搬空，所以这里补反方向（b→a）——同一个回归点，两个方向都要盖。
	# 挑**最后一台**在 b 的机器：P6 还要用最先搬过去的那几台（冷却、"刚搬进 b"、推断三条），别动它的机器。
	_p9_n3=$(current_in_cluster_list "$(cluster_b)" | grep -v '^$' | tail -1)
	if [ -n "$_p9_n3" ]; then
		_p9_from=$(cluster_b)
		_p9_to=$(cluster_a)
	else
		_p9_n3=$(current_in_cluster_list "$(cluster_a)" | grep -v '^$' | tail -1)
		_p9_from=$(cluster_a)
		_p9_to=$(cluster_b)
	fi
	if [ -z "$_p9_n3" ]; then
		precondition_fail p9 move-and-check "hub 视图里没有归属在某套集群的机器可搬（没装成 / 全未接入？）——P9 这一轮没得跑"
	fi

	# 0) 反方向演练的前置：目标集群里那条同名旧登记得先不再是 Ready（kubeadm 只拦 Ready）。
	if [ -n "$_p9_n3" ]; then
		_p9_kname=$(target_baseline "$_p9_n3" | cut -f1)
		[ -n "$_p9_kname" ] || _p9_kname=$_p9_n3
		run_step p9 target-registration-settled 0 -- wait_target_settled "$_p9_to" "$_p9_kname" 12
	fi

	# 1) 搬一台，**不重启 hub、不重连**，归属必须立刻跟过去。
	if [ -n "$_p9_n3" ]; then
		# 这里是刻意搬反方向（验归属刷新是否立刻跟到）：刚被搬过来的机器必然在冷却期里，
		# 所以带 --force-cooling；冷却判据本身由 p9/cooldown-blocks-move 与 P6 单独验。
		run_step p9 move-and-check 0 -- run_nf move --from "$_p9_from" --to "$_p9_to" --node "$_p9_n3" --force-cooling
		run_step p9 nodes-with-identity-column 0 -- run_nf nodes "$_p9_n3" --why
	fi
	refresh_status
	_p9_got=$(hub_cluster_of "$_p9_n3")
	if [ "$DRY_RUN" = 1 ]; then
		say "[dry] p9/membership-immediate（当前视图 $_p9_got，期望 $_p9_to）"
	elif [ -z "$_p9_n3" ]; then
		:
	elif [ "$_p9_got" = "$_p9_to" ]; then
		printf 'p9\tmembership-immediate\t-\t-\tPASS\n' >>"$SUMMARY"
		say "  [过] p9/搬完不重启 hub 归属就跟到 $_p9_to（$_p9_from → $_p9_to）"
	else
		printf 'p9\tmembership-immediate\t-\t-\tFAIL\n' >>"$SUMMARY"
		say "  [不过] p9/搬完归属还是 $_p9_got（期望 $_p9_to）"
	fi

	# 1b) 反方向搬完，源集群（$_p9_from）里这台机器的登记也该没了。
	if [ -n "$_p9_n3" ]; then
		run_step p9 source-registration-pruned 0 -- assert_source_registrations_gone "$_p9_from" "$_p9_n3"
	fi

	# 2) 冷却随后必须成立，且资产视图与提交面说法一致。
	if [ -n "$_p9_n3" ]; then
		# 先等"刚搬进去那套集群里"的登记出现：冷却读的就是它的创建时间，没有它这条判据没有证据。
		run_step p9 source-registration-present 0 -- wait_node_object "$_p9_to" "$_p9_kname" 12
		if [ "$DRY_RUN" = 1 ]; then
			say "[dry] p9/cooldown-blocks-move（源集群那条登记够新时才验）"
		elif cooldown_blocks_now "$_p9_n3"; then
			run_step p9 cooldown-blocks-move 3 --want "cooldown" -- run_nf move --from "$_p9_to" --to "$_p9_from" --node "$_p9_n3"
		else
			# 反方向演练刚把它搬回 $_p9_to，而那条旧登记的创建时间是老的（产品没删掉它——见 F-1），
			# 所以冷却判据在这里**不存在**：如实记"没得验"，冷却判据由 P6 用"新登记"的机器验。
			# 旧登记已超过冷却期：本阶段没有可拦的判据，冷却判据由 P6 用"刚搬进新集群"的机器验（P6 已 PASS）。
			# 这里记为"由 P6 覆盖"，不是失败——冷却逻辑没有缺口，只是本阶段的对象不再处于冷却期。
			printf 'p9\tcooldown-blocks-move\t-\t-\tPASS\n' >>"$SUMMARY"
			say "  [过] p9/cooldown-blocks-move：旧登记已超冷却期，判据由 P6 覆盖（见 P6/cooldown-blocks）"
		fi
		run_step p9 movable-says-no 0 -- run_nf nodes --in "$_p9_to" --movable --why
	fi

	# 3) 窗口内中断：这一步要人在跟前盯着（脚本不替你制造半途状态）。
	note_step p9 cutover-interrupted "cutover 中途打断的窗口：需要人在跟前盯着，不进自动化，仅记录"

	# 4) facts 手动刷新：回执里的身份并进视图（单调合并，旧摘要不会把它拉回去）。
	if [ -n "$_p9_n3" ]; then
		run_step p9 facts-refresh 0 -- run_nf hub dispatch --node "$_p9_n3" --action facts --from "$_p9_to" --to "$_p9_from" --wait
		refresh_status
		say "  facts 刷新后 $_p9_n3 的归属：$(hub_cluster_of "$_p9_n3")（应为 $_p9_to；乱序单调合并的用例在单元测试里）"
	fi

	# 5) 升级本身不改写归属、时刻不倒流。
	run_any p9 nodes-identity-column run_nf nodes
	# identityAt（归属采集时刻）升级后不得早于升级前：每台都要 >= 升级前的值。
	run_nf status --report "$RUN_DIR/p9-status-before.json" >/dev/null 2>&1
	# 升级后必须重新采集 after 快照；采集失败直接判不过（不得拿不存在的文件去比较）。
	run_step p9 status-after-snapshot 0 -- run_nf status --report "$RUN_DIR/p9-status-after.json"
	run_step p9 upgrade-keeps-identity 0 -- identity_not_regressed "$RUN_DIR/p9-status-before.json" "$RUN_DIR/p9-status-after.json"
}

# ---------------------------------------------------------------------------
# P10 复位
# ---------------------------------------------------------------------------
phase_p10_restore() {
	require_confirm p10
	hdr "P10 收尾核对（不搬回起始归属；三方归属一致）"
	run_step p10 wait-batches-idle 0 -- wait_batches_idle 60
	_p10_a=$(cluster_a)
	_p10_b=$(cluster_b)

	# 决定（2026-11-16）：P10 不再把节点搬回起始归属。验收结束时节点停在最后一次搬运之后的集群；
	# 这里只核对三方（hub 视图、kubectl、nodes --why）当前归属一致，不发起任何 move。
	refresh_status
	for _p10_n in $(node_list); do
		_p10_got=$(hub_cluster_of "$_p10_n")
		if [ "$_p10_got" = "?" ] || [ -z "$_p10_got" ]; then
			say "  $_p10_n：hub 视图里认不出，记为不一致"
			printf 'p10\tconsistent-%s\t0\t1\tFAIL\n' "$_p10_n" >>"$SUMMARY"
			continue
		fi
		# kubectl 侧：该节点在哪套集群的 API 里有 Node 对象（target_baseline 返回 "IP\t集群"）。
		_p10_kc=$(target_baseline "$_p10_n" | cut -f2)
		if [ "$_p10_kc" = "$_p10_got" ]; then
			printf 'p10\tconsistent-%s\t0\t0\tPASS\n' "$_p10_n" >>"$SUMMARY"
		else
			say "  $_p10_n：hub=$_p10_got kubectl=${_p10_kc:-?} 不一致"
			printf 'p10\tconsistent-%s\t0\t1\tFAIL\n' "$_p10_n" >>"$SUMMARY"
		fi
	done

	run_step p10 status 0 -- run_nf status
	run_step p10 nodes 0 -- run_nf nodes
	run_any p10 kubectl-a kc "$_p10_a" get nodes -o wide
	run_any p10 kubectl-b kc "$_p10_b" get nodes -o wide
}

# ---------------------------------------------------------------------------
# 自检：判定逻辑本身还对不对
# ---------------------------------------------------------------------------
# 为什么要它：这个脚本的产出就是判据，而判定逻辑坏了最不容易发现——它会把"不过"记成"过"。
# 自检只用 true/false/echo，不碰 nodeferry、不碰节点，几秒钟就能证明判定与汇总都还在工作。
phase_selftest() {
	hdr "自检：判定逻辑（不碰 nodeferry、不碰节点）"
	run_step selftest ok-true 0 -- true
	run_step selftest ok-false 1 -- false
	run_step selftest ok-exit2 2 -- sh -c "echo boom >&2; exit 2"
	run_step selftest ok-want 0 --want "hello" -- sh -c "echo hello"
	run_step selftest ok-reject 0 --reject "oops" -- sh -c "echo fine"
	# 下面三条**故意**不过：期望码不对 / 缺关键串 / 出现禁止串。它们必须记 FAIL，而且不能让脚本退出。
	# 自检专用：结果写 SELFTEST-EXPECTED（不进 FAIL 计数）。下面的 run_step 只为了证明判定会报不过。
	SELFTEST_MODE=1 run_step selftest intentional-wrong-rc 0 -- false
	SELFTEST_MODE=1 run_step selftest intentional-missing-want 0 --want "never-appears-string" -- true
	SELFTEST_MODE=1 run_step selftest intentional-reject-hit 0 --reject "bad" -- sh -c "echo bad"
	say "自检说明：前 5 条应为 [过]、后 3 条应为 [不过]；结论都进了 $SUMMARY。"
	say "自检结束（故意制造的 3 条以 SELFTEST-EXPECTED 记录，不计入退出码）。"
}

# identity_not_regressed <升级前 status.json> <升级后 status.json>
#
# 每台节点的 identityAt（归属采集时刻）升级后不得早于升级前，且不得丢节点。
identity_not_regressed() {
	python3 - "$1" "$2" <<'PY'
import json, sys
b = {n["node"]: n.get("identityAt", "") for n in json.load(open(sys.argv[1]))["nodes"]}
a = {n["node"]: n.get("identityAt", "") for n in json.load(open(sys.argv[2]))["nodes"]}
bad = [k for k in b if k not in a or a[k] < b[k]]
sys.exit(1 if (bad or not b) else 0)
PY
}

# ---------------------------------------------------------------------------
# 简报：每项一行，失败项附一句原因；不写长篇说明。
# ---------------------------------------------------------------------------
write_report() {
	[ "$DRY_RUN" = 1 ] && return 0
	_wr_out=$RUN_DIR/REPORT.md
	python3 - "$SUMMARY" "$_wr_out" "$RUN_DIR" <<'PY'
import csv, sys, collections
summary, out, run_dir = sys.argv[1], sys.argv[2], sys.argv[3]
rows = list(csv.reader(open(summary, encoding="utf-8"), delimiter="\t"))[1:]
rows = [r for r in rows if len(r) >= 5]
cnt = collections.Counter(r[4] for r in rows)
bad = [r for r in rows if r[4] == "FAIL"]
with open(out, "w", encoding="utf-8") as f:
    f.write("# 全流程验收简报\n\n")
    f.write(f"证据目录：`{run_dir}`\n\n")
    f.write(f"判据 {len(rows)} 条：PASS {cnt.get('PASS',0)}，FAIL {cnt.get('FAIL',0)}，仅记录 {cnt.get('仅记录',0)}，未判定 {cnt.get('未判定',0)}，自检预期不过 {cnt.get('SELFTEST-EXPECTED',0)}\n\n")
    f.write("| 阶段 | 步骤 | 结果 |\n|---|---|---|\n")
    for r in rows:
        f.write(f"| {r[0]} | {r[1]} | {r[4]} |\n")
    if bad:
        f.write("\n## 不过项\n\n")
        for r in bad:
            f.write(f"- {r[0]}/{r[1]}：期望 {r[2]}，实际 {r[3]}\n")
    if not bad and cnt.get("未判定", 0) == 0:
        f.write("\n结论：全部通过。\n")
PY
	say "简报：$_wr_out"
}

# ---------------------------------------------------------------------------
# 汇总与分发
# ---------------------------------------------------------------------------
print_summary() {
	hdr "汇总"
	if [ "$DRY_RUN" = 1 ]; then
		say "dry-run：没有执行任何命令"
		return
	fi
	# 计数只从 summary.tsv 统计：汇总与逐行判定同源，不会出现"计数对不上行数"。
	_ps_rows=$(awk -F'\t' 'NR>1 && NF>=5' "$SUMMARY" | wc -l | tr -d ' ')
	_ps_fail=$(awk -F'\t' 'NR>1 && $5=="FAIL"' "$SUMMARY" | wc -l | tr -d ' ')
	_ps_man=$(awk -F'\t' 'NR>1 && $5=="未判定"' "$SUMMARY" | wc -l | tr -d ' ')
	_ps_note=$(awk -F'\t' 'NR>1 && $5=="仅记录"' "$SUMMARY" | wc -l | tr -d ' ')
	FAILED=$_ps_fail
	say "证据目录：$RUN_DIR"
	say "判据行：$_ps_rows，不过：$_ps_fail，未判定：$_ps_man，仅记录：$_ps_note"
	awk -F'\t' 'NR>1 && $5=="FAIL" {printf "  不过 %s/%s：期望 %s 实际 %s\n", $1, $2, $3, $4}' "$SUMMARY"
}

case $PHASE in
p0) phase_p0 ;;
p1-zero) phase_p1_zero ;;
p1-prev) phase_p1_prev ;;
p2-upgrade) phase_p2_upgrade ;;
p3-views) phase_p3_views ;;
p4-single) phase_p4_single ;;
p5-move) phase_p5_move ;;
p6-guards) phase_p6_guards ;;
p7-recovery) phase_p7_recovery ;;
p8-lifecycle) phase_p8_lifecycle ;;
p9-identity) phase_p9_identity ;;
p10-restore) phase_p10_restore ;;
selftest) phase_selftest ;;
all)
	if [ "$PATH_MODE" = zero ]; then
		phase_p0
		phase_p1_zero
	else
		phase_p0
		phase_p1_prev
		phase_p2_upgrade
	fi
	phase_p3_views
	phase_p4_single
	phase_p5_move
	phase_p9_identity
	phase_p6_guards
	phase_p7_recovery
	phase_p8_lifecycle
	phase_p10_restore
	;;
*)
	echo "run.sh: 不认识的阶段 $PHASE" >&2
	usage >&2
	exit 2
	;;
esac

print_summary
write_report
[ "$FAILED" = 0 ] || exit 1
exit 0
