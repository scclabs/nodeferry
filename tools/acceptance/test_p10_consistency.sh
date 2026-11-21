#!/bin/sh
# 离线回归：P10 的归属三方比较（hub 视图 vs kubectl）统一按 node 名判定。
#
# 为什么要它：真机 2026-11-18 的 P10 判据把 5 台都判成"不一致"。根因之一是 IP 与名字混用：
# hub_cluster_of 旧版用 address/machineId 的子串匹配，IP 能查到而名字查不到，两条路径结果不一致。
# 现在的规范：节点统一用集群里的 node 名判定；IP 只在 SSH 连接与 target_baseline 的换名处出现。
# 这个测试用固定样本覆盖这一点，不碰执行机、不碰节点，任何人在本地都能跑：
#
#   sh tools/acceptance/test_p10_consistency.sh
#
# 它从 run.sh 里原样抽取 hub_cluster_of / kcfg / kc / cluster_nodes_table / target_baseline，
# 因此测的是脚本里的真实函数，而不是另写一份。

set -eu

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
RUN_SH="$ROOT/tools/acceptance/run.sh"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

# --- 固定样本 1：hub 报告（nodeferry.report/v1，status），节点按 node 名 ---
cat >"$TMP/status-report.json" <<'JSON'
{"schema":"nodeferry.report/v1","kind":"status","nodes":[
 {"node":"cn-192-168-3-50","machineId":"b9612af2a38445e3aabe8ba27e55387f","cluster":"maas","membership":"assigned","address":"192.168.3.50:49370"},
 {"node":"cn-192-168-3-51","machineId":"8be39801f4e34b3d9f856c06920c68cc","cluster":"maas","membership":"assigned","address":"192.168.3.51:42174"},
 {"node":"cn-192-168-3-52","machineId":"209283e7c5934b13bf7273f0d85fb184","cluster":"mlops","membership":"assigned","address":"192.168.3.52:33772"},
 {"node":"cn-192-168-3-53","machineId":"0afe0716ad75470dbaa2fa52e7a92ae5","cluster":"mlops","membership":"assigned","address":"192.168.3.53:49370"},
 {"node":"cn-192-168-3-54","machineId":"9c7477922d914f9bb09125271fef746a","cluster":"maas","membership":"assigned","address":"192.168.3.54:36788"}
]}
JSON

# --- 固定样本 2：kubectl get nodes 的桩，按 kubeconfig 文件名给出固定输出（name \t InternalIP）---
mkdir -p "$TMP/kube"
: >"$TMP/kube/maas.yaml"
: >"$TMP/kube/mlops.yaml"
cat >"$TMP/fake-kubectl" <<'SH'
#!/bin/sh
kc_file=
while [ $# -gt 0 ]; do
	case $1 in
	--kubeconfig) kc_file=$2; shift 2 ;;
	*) break ;;
	esac
done
case $kc_file in
*maas.yaml)
	printf 'cn-192-168-3-50\t192.168.3.50\ncn-192-168-3-51\t192.168.3.51\ncn-192-168-3-54\t192.168.3.54\nmn-192-168-3-21\t192.168.3.21\n' ;;
*mlops.yaml)
	printf 'cn-192-168-3-52\t192.168.3.52\ncn-192-168-3-53\t192.168.3.53\nmn-192-168-3-31\t192.168.3.31\n' ;;
*) echo "fake-kubectl: unknown kubeconfig $kc_file" >&2; exit 1 ;;
esac
SH
chmod +x "$TMP/fake-kubectl"

# 从 run.sh 抽取一个顶层函数（从 "name()" 行到第一个单独的 "}" 行）。
extract() {
	awk -v fn="$1" '
		$0 ~ "^" fn "\\(\\)" { on = 1 }
		on { print }
		on && /^}/ { exit }
	' "$RUN_SH"
}

pass=0
fail=0
check() {
	# check <描述> <期望> <实际>
	if [ "$2" = "$3" ]; then
		pass=$((pass + 1))
		echo "  [PASS] $1 (got=$3)"
	else
		fail=$((fail + 1))
		echo "  [FAIL] $1: expected=$2 got=$3"
	fi
}

{
	extract kcfg
	extract kc
	extract cluster_nodes_table
	extract target_baseline
	extract hub_cluster_of
	extract hub_node_name
	extract current_in_cluster_list
} >"$TMP/funcs.sh"

# refresh_status 会真连 hub；离线测试里它只需保证 STATUS_JSON 已就位，桩成空操作。
refresh_status() { :; }
export KUBE_DIR="$TMP/kube" KUBECTL="$TMP/fake-kubectl" CLUSTERS="maas mlops"
export STATUS_JSON="$TMP/status-report.json"
# shellcheck disable=SC1090
. "$TMP/funcs.sh"

echo "== hub_cluster_of：按 node 名查归属"
check "hub by name cn-192-168-3-50" "maas"  "$(hub_cluster_of cn-192-168-3-50)"
check "hub by name cn-192-168-3-52" "mlops" "$(hub_cluster_of cn-192-168-3-52)"
check "hub unknown name -> ?"       "?"     "$(hub_cluster_of cn-192-168-3-99)"
check "hub by IP is not a key -> ?" "?"     "$(hub_cluster_of 192.168.3.50)"

echo "== hub_node_name：IP 与名字都解析成 hub 登记的 node 名（报告字段 node）"
check "hub_node_name by IP -> node name" "cn-192-168-3-50" "$(hub_node_name 192.168.3.50)"
check "hub_node_name by name -> itself"  "cn-192-168-3-50" "$(hub_node_name cn-192-168-3-50)"

echo "== target_baseline（kubectl 侧）：IP 换成 node 名 + 集群"
check "kube by IP 192.168.3.50"      "cn-192-168-3-50	maas" "$(target_baseline 192.168.3.50)"
check "kube by name cn-192-168-3-50" "cn-192-168-3-50	maas" "$(target_baseline cn-192-168-3-50)"

echo "== P10 同款比较：IP 先换成 node 名，再用 node 名查 hub 与 kubectl，两边必须一致"
for ip in 192.168.3.50 192.168.3.51 192.168.3.52 192.168.3.53 192.168.3.54; do
	name=$(target_baseline "$ip" | cut -f1)
	kc_cluster=$(target_baseline "$ip" | cut -f2)
	hub=$(hub_cluster_of "$name")
	check "P10 $ip ($name) hub==kube" "$kc_cluster" "$hub"
done

echo
echo "result: $pass passed, $fail failed"
[ "$fail" -eq 0 ]

# ---------------------------------------------------------------------------
# P10 循环本身：用固定样本驱动真实循环体，检查三类分支写对的行。
# ---------------------------------------------------------------------------
# 从 run.sh 抽出 P10 的 for 循环（"for _p10_n in" 到与之配对的 "\tdone"）。
p10_loop=$(awk '
	/^\tfor _p10_n in \$\(node_list\); do$/ { on = 1 }
	on { print }
	on && /^\tdone$/ { exit }
' "$RUN_SH")
[ -n "$p10_loop" ] || { echo "cannot extract P10 loop from run.sh" >&2; exit 2; }

# 驱动环境：DRY_RUN=0、记录到临时 summary，节点列表换成 5 台 IP（与真机 NODES 一致）。
SUMMARY="$TMP/summary.tsv"; : >"$SUMMARY"
RUN_DIR="$TMP/run"; mkdir -p "$RUN_DIR"
DRY_RUN=0
NODES="192.168.3.50 192.168.3.51 192.168.3.52 192.168.3.53 192.168.3.54 192.168.3.99"
node_list() { printf '%s\n' $NODES; }
say() { :; }
# record_row 与 run.sh 同口径：按 DRY_RUN 写 SUMMARY。
record_row() {
	[ "$DRY_RUN" = 0 ] && printf '%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" "$5" >>"$SUMMARY"
}
export SUMMARY RUN_DIR DRY_RUN NODES
# shellcheck disable=SC1090
. "$TMP/funcs.sh"
compare_out="$RUN_DIR/p10-compare.tsv"
# 表头与 run.sh 第 1523 行同口径：它不在循环里，所以驱动这里要显式写一次。
printf 'ip\tnode\thub\tkube\tverdict\n' >"$compare_out"
eval "$p10_loop" || { echo "P10 loop failed to run" >&2; exit 2; }

echo "== P5 源选择：按当下归属（不读基线）"
# 现场形态：mlops 当下有 3 台（50,51,54），maas 2 台（52,53）。基线（清零前）与之不同，不能用。
cur_status="$TMP/status-cur.json"
python3 - "$TMP/status-report.json" "$cur_status" <<'PYX'
import json, sys
d = json.load(open(sys.argv[1]))
now = {"cn-192-168-3-50":"mlops","cn-192-168-3-51":"mlops","cn-192-168-3-54":"mlops",
       "cn-192-168-3-52":"maas","cn-192-168-3-53":"maas"}
for n in d["nodes"]:
    n["cluster"] = now[n["node"]]
json.dump(d, open(sys.argv[2], "w"))
PYX
STATUS_JSON="$cur_status"
check "current mlops 有 3 台（源选择的输入）" "3" "$(current_in_cluster_list mlops | grep -c .)"
check "源第 1 台 = 当下 mlops 的第 1 台" "cn-192-168-3-50" "$(current_in_cluster_list mlops | sed -n 1p)"
check "批次清单（第 3 台起）= 54" "cn-192-168-3-54" "$(current_in_cluster_list mlops | grep -v '^$' | sed -n '3,$p')"

echo "== P10 循环：三类分支"
check "P10 5 台 PASS 行数"       "5" "$(grep -c 'consistent-.*PASS' "$SUMMARY")"
check "P10 不在任何集群 -> FAIL" "FAIL" "$(awk -F'\t' '$2=="consistent-192.168.3.99"{print $5}' "$SUMMARY")"
check "对比证据有 6 行表头+数据" "7" "$(wc -l <"$RUN_DIR/p10-compare.tsv" | tr -d ' ')"
check "证据里 .50 归属 maas" "maas" "$(awk -F'\t' '$1=="192.168.3.50"{print $3}' "$RUN_DIR/p10-compare.tsv")"

echo
cat "$RUN_DIR/p10-compare.tsv"
echo "result (with P10 loop): $pass passed, $fail failed"
[ "$fail" -eq 0 ]
