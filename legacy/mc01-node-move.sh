#!/usr/bin/env bash
# mc01-node-move.sh —— A′（kubeadm join 重建身份）全流程编排器：7 步人工流程 → 1 条命令
#
# 设计取向（可靠性 > 速度）：
#   1. **无副作用优先**：所有“目标侧准备”（推配置、取 token）都在任何破坏性动作之前完成；
#      任一步失败时，节点仍完好地跑在源集群里，重试即可。
#   2. **先有回滚点再动手**：进入破坏性阶段前必打快照，快照路径写进作业台账。
#   3. **每步有硬门禁**：不是“跑完就算”，而是每步都有可判定判据（kubelet 必须已停、
#      kubelet.conf 必须已归档、代理 upstream 必须等于目标控制面、节点 CA 必须换成目标集群、
#      目标集群必须看到 Ready）。
#   4. **顺序即安全**：render-proxy 会改写节点 /etc/nginx + manifests 并 `systemctl restart kubelet`
#      ⇒ 它**必须在 kubelet 停止且旧身份归档之后**执行，否则节点立刻串到目标集群。
#   5. **可续跑 / 可回滚 / 可审计**：每步落台账，`resume` 从断点继续，`rollback` 回到源集群，
#      全量输出留档到 ${LOG_DIR}。
#
# 在**目标集群的任一控制面**上执行（本机 CA 指纹必须等于目标集群 CA 指纹，自带防串集群门禁）。
#
# 用法:
#   sudo mc01-node-move.sh plan     --from <tag> --to <tag> --node <ip|name>
#   sudo mc01-node-move.sh move     --from <tag> --to <tag> --node <ip|name> --yes [选项]
#   sudo mc01-node-move.sh resume   [--job <id>] [--yes]
#   sudo mc01-node-move.sh rollback [--job <id>] --yes
#   sudo mc01-node-move.sh status   [--job <id>]
#   sudo mc01-node-move.sh clusters
#
# 选项:
#   --yes / -y        非交互确认（move / rollback 必填）
#   --dry-run         只做 preflight 并打印每步命令（等同 plan）
#   --force           允许节点上存在非 DaemonSet 负载（默认拒绝）
#   --allow-skew      允许节点与目标集群 kubelet/containerd/runc 版本不一致（默认拒绝）
#   --continue        多节点：某台失败后继续下一台（默认停止）
#   --auto-rollback   破坏性步骤失败时自动把该节点回滚到源集群
#   --timeout N       watch Ready 超时秒数（默认 300）
#   --node a,b        多台节点（按顺序逐台执行，也可重复给 --node）
set -uo pipefail

SCRIPT_NAME="$(basename "$0")"
SCRIPT_VERSION="1.0.0"

TOOLS_DIR="${TOOLS_DIR:-/root/tools}"
LOG_DIR="${LOG_DIR:-$TOOLS_DIR/logs}"
JOB_DIR="${JOB_DIR:-$TOOLS_DIR/jobs}"
JOIN_SCRIPT_NAME="mc01-node-join.sh"
ADMIN_SCRIPT_NAME="mc01-join-admin.sh"
CLUSTER_CONF="${CLUSTER_CONF:-$TOOLS_DIR/mc01-clusters.conf}"
LOCK_FILE="${LOCK_FILE:-/var/lock/mc01-node-move.lock}"
ADMIN="$TOOLS_DIR/$ADMIN_SCRIPT_NAME"
JOIN="$TOOLS_DIR/$JOIN_SCRIPT_NAME"

FROM_TAG=""; TO_TAG=""; NODES=()
ASSUME_YES=0; DRY_RUN=0; FORCE=0; ALLOW_SKEW=0; CONT_ON_ERR=0; AUTO_ROLLBACK=0
WAIT_TIMEOUT=300
JOB_ID=""; JOB_PATH=""; NODE_IP=""; NODE_NAME=""; RESUME_FROM=""; RESUME_JOB=""; FAILED_STEP=""; CLEAN_TARGET=0

BOLD=$'\033[1m'; NC=$'\033[0m'; RED=$'\033[31m'; GRN=$'\033[32m'; YEL=$'\033[33m'; CYN=$'\033[36m'
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=8 -o LogLevel=ERROR)

step() { printf '\n%s===== %s =====%s\n' "$BOLD" "$*" "$NC"; }
sub()  { printf '\n%s--- %s ---%s\n' "$BOLD" "$*" "$NC"; }
ok()   { printf '  %s[ OK ]%s %s\n' "$GRN" "$NC" "$*"; }
info() { printf '%s[INFO]%s %s\n' "$CYN" "$NC" "$*"; }
warn() { printf '  %s[WARN]%s %s\n' "$YEL" "$NC" "$*" >&2; }
err()  { printf '  %s[FAIL]%s %s\n' "$RED" "$NC" "$*" >&2; }
die()  { err "$*"; exit 1; }

# ---------- 集群注册表（tag ↔ 控制面 / CA 指纹 绑定，防张冠李戴） ----------
REG_FALLBACK_TAGS="maas mlops"   # 无注册表文件时的内置默认（仅有这两套）
# 正则放变量：[[ =~ ]] 内联含 \| 会触发 bash 解析错误
REG_LINE_RE='^[A-Za-z0-9_.-]+\|[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+\|[0-9. ]+\|[0-9a-fA-F]{64}$'

registry_rows() { # 输出规范化后的行：tag|master|cp_ips|ca_fp（去注释/空行/首尾空白）
  [[ -r "$CLUSTER_CONF" ]] || return 1
  local ln
  while IFS= read -r ln || [[ -n "$ln" ]]; do
    ln="${ln%%#*}"
    # 归一：去首尾空白 + 去 `|` 两侧空白（人写文件常带空格；CP_IPS 内部的空格保留）
    ln="$(printf '%s' "$ln" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//; s/[[:space:]]*|[[:space:]]*/|/g')"
    [[ -n "$ln" ]] && printf '%s\n' "$ln"
  done <"$CLUSTER_CONF"
}
registry_validate() { # 格式 + tag 重复检查；错误直接指出行号
  [[ -r "$CLUSTER_CONF" ]] || return 0
  local n=0 bad=0 seen=" " ln tag raw
  while IFS= read -r ln || [[ -n "$ln" ]]; do
    n=$((n+1)); raw="$ln"
    ln="${ln%%#*}"; ln="$(printf '%s' "$ln" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//; s/[[:space:]]*|[[:space:]]*/|/g')"
    [[ -z "$ln" ]] && continue
    if ! [[ "$ln" =~ $REG_LINE_RE ]]; then
      err "注册表格式错误 $CLUSTER_CONF:$n → $raw（期望 tag|master|cps|ca_sha256）"; bad=1; continue
    fi
    tag="${ln%%|*}"
    [[ "$seen" == *" $tag "* ]] && { err "注册表 tag 重复: $tag（$CLUSTER_CONF:$n）"; bad=1; }
    seen="$seen$tag "
  done <"$CLUSTER_CONF"
  return $bad
}
registry_tags() {
  if [[ -r "$CLUSTER_CONF" ]]; then registry_rows | cut -d'|' -f1; else printf '%s\n' $REG_FALLBACK_TAGS; fi
  return 0
}
cluster_field() { # $1=tag $2=列号（2=master 3=cp_ips 4=ca_fp）
  local row=""
  [[ -r "$CLUSTER_CONF" ]] && row="$(registry_rows | awk -F'|' -v t="$1" '$1==t{print; exit}')"
  if [[ -n "$row" ]]; then printf '%s\n' "$row" | cut -d'|' -f"$2"; return 0; fi
  # 有注册表文件但无此 tag ⇒ 不猜（避免打错 tag 静默落到默认集群）
  [[ -r "$CLUSTER_CONF" ]] && return 0
  case "${1}:${2}" in
    maas:2)  echo 192.168.3.21 ;;
    maas:3)  echo "192.168.3.21 192.168.3.22 192.168.3.23" ;;
    maas:4)  echo cfb35f3c9c19a5570cd0da1a0ee619ad2403ba47341621f92daa73257da36675 ;;
    mlops:2) echo 192.168.3.31 ;;
    mlops:3) echo "192.168.3.31 192.168.3.32 192.168.3.33" ;;
    mlops:4) echo 9b36ca802de5ae95aa6d804c5403f2667ade2ab899b39266b76cb1ae62269eb9 ;;
  esac
}
cluster_ok() { # $1=tag ：三项齐全且指纹为 64 位十六进制
  local t="$1"
  [[ -n "$(cluster_field "$t" 2)" && -n "$(cluster_field "$t" 3)" ]] || return 1
  [[ "$(cluster_field "$t" 4)" =~ ^[0-9a-fA-F]{64}$ ]] || return 1
  return 0
}
c_cps()    { cluster_field "$1" 3; }
c_cafp()   { cluster_field "$1" 4; }
c_master() { cluster_field "$1" 2; }
CA_FP_CMD='openssl x509 -in /etc/kubernetes/ssl/ca.crt -noout -pubkey 2>/dev/null | openssl pkey -pubin -outform der 2>/dev/null | sha256sum | cut -d" " -f1'
local_cafp()  { [[ -r /etc/kubernetes/ssl/ca.crt ]] || { echo ""; return; }; eval "$CA_FP_CMD"; }
remote_cafp() { ssh "${SSH_OPTS[@]}" "root@$1" "$CA_FP_CMD" 2>/dev/null; }
node_root()   { local ip="$1"; shift; ssh "${SSH_OPTS[@]}" "root@$ip" "$@" 2>/dev/null; }
node_root_e() { local ip="$1"; shift; ssh "${SSH_OPTS[@]}" "root@$ip" "$@" 2>&1; }
srv_kc() { # $1=控制面IP ; 其余 = kubectl 参数（在远端执行）
  local cp="$1"; shift
  ssh "${SSH_OPTS[@]}" "root@$cp" "KUBECONFIG=\$( [ -r /etc/kubernetes/admin.conf ] && echo /etc/kubernetes/admin.conf || echo /root/.kube/config ) kubectl $*" 2>/dev/null
}

# ---------- 作业台账 ----------
job_path() { if [[ -z "${1:-}" ]]; then readlink -f "$JOB_DIR/latest" 2>/dev/null; else echo "$JOB_DIR/$1"; fi; }
job_new() {
  JOB_ID="$(date +%Y%m%d-%H%M%S)-$NODE_NAME"
  JOB_PATH="$JOB_DIR/$JOB_ID"; mkdir -p "$JOB_PATH"
  cat >"$JOB_PATH/meta" <<EOF
JOB_ID=$JOB_ID
NODE_NAME=$NODE_NAME
NODE_IP=$NODE_IP
FROM=$FROM_TAG
TO=$TO_TAG
STARTED=$(date '+%F %T')
STATE=running
HOST=$(hostname)
EOF
  ln -sfn "$JOB_PATH" "$JOB_DIR/latest"
}
job_meta() { [[ -f "$(job_path "$1")/meta" ]] && sed -n "s/^$2=//p" "$(job_path "$1")/meta" | head -1; return 0; }
job_set() { # $1=key $2=value
  local f="$JOB_PATH/meta"
  if grep -q "^$1=" "$f" 2>/dev/null; then sed -i "s|^$1=.*|$1=$2|" "$f"; else printf '%s=%s\n' "$1" "$2" >>"$f"; fi
}
job_step_done() { printf '%s rc=%s secs=%s\n' "$1" "$2" "$3" >>"$JOB_PATH/steps.log"; }

#===============================================================================
usage() {
cat <<EOF
${BOLD}${SCRIPT_NAME} v${SCRIPT_VERSION}${NC} —— A′ 全流程编排（kubeadm join 重建身份；7 步 → 1 条命令）

用法（在**目标集群控制面**执行）:
  sudo ${SCRIPT_NAME} plan     --from <tag> --to <tag> --node <ip|name>
  sudo ${SCRIPT_NAME} move     --from <tag> --to <tag> --node <ip|name> --yes [选项]
  sudo ${SCRIPT_NAME} resume   [--job <id>] [--yes]
  sudo ${SCRIPT_NAME} rollback [--job <id>] --yes
  sudo ${SCRIPT_NAME} status   [--job <id>]
  sudo ${SCRIPT_NAME} clusters

步骤（顺序即安全）:
  0 preflight      只读体检：本机=目标集群？节点=源集群？有无租户负载？版本可互换？磁盘够？目标侧有无残骸？
  1 snapshot       节点侧打快照（回滚锚点）—— 破坏性阶段前最后一道保险
  2 target-prep    目标侧准备：push-config（只推 staging，无副作用）+ token（校验 CA hash 属目标集群）
  3 source-cleanup 源控制面 cleanup：删 Node 对象 + 残留 CSR —— 破坏性起点
  4 detach         节点侧：停 kubelet → 清容器/沙箱/CNI/BPF/nft → 归档旧身份
  5 render-proxy   目标侧：重渲染 nginx 代理下发（会 restart kubelet ⇒ 必须在上一步之后）
  6 join           节点侧：kubeadm join + SERVER_OVERRIDE=localhost:6443
  7 verify         watch Ready + 节点自检 + 控制面 verify + 节点 CA 指纹 == 目标集群

选项:
  --yes/-y         非交互确认（move / rollback 必填）
  --dry-run        只做 preflight 并打印每步命令
  --force          允许节点上存在非 DaemonSet 负载；并允许沿用目标集群的残留 Node/CiliumNode
  --clean-target   发现目标集群残留 Node/CiliumNode 时先删掉再加入（推荐，保证 IPAM 口径干净）
  --allow-skew     允许节点与目标集群 kubelet/containerd/runc 版本不一致
  --continue       多节点：某台失败后继续
  --auto-rollback  破坏性步骤失败时自动回滚该节点到源集群
  --timeout N      watch 超时（默认 ${WAIT_TIMEOUT}s）
  --node a,b       多台节点

台账: ${JOB_DIR}/<jobid>/{meta,steps.log}（latest 指向最近一次）
日志: ${LOG_DIR}/move-<时间>-<子命令>.log
集群注册表: ${CLUSTER_CONF}（格式 tag|master-ip|cp-ips|ca-fingerprint；缺省用内置两集群）
EOF
}

# ---------- 解析与体检 ----------
resolve_node() { # $1 = ip 或 name ；设置 NODE_IP / NODE_NAME
  local arg="$1"
  if [[ "$arg" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    NODE_IP="$arg"
    NODE_NAME="$(node_root "$NODE_IP" 'hostname' || true)"
  else
    NODE_NAME="$arg"
    NODE_IP="$(srv_kc "$(c_master "$FROM_TAG")" "get node $NODE_NAME -o wide --no-headers" | awk '{print $6}')"
  fi
  [[ -n "$NODE_NAME" && -n "$NODE_IP" ]]
}

preflight() {
  sub "preflight（只读，无副作用）"
  local rc=0

  [[ -n "$FROM_TAG" && -n "$TO_TAG" ]] || { err "必须指定 --from 与 --to"; return 1; }
  [[ "$FROM_TAG" != "$TO_TAG" ]] || { err "--from 与 --to 不能相同"; return 1; }
  # 注册表先自检（格式/tag 重复），再确认用到的两个 tag 可用；错误必须直接指名道姓
  registry_validate || { err "注册表有错，请先修正 $CLUSTER_CONF"; return 1; }
  local t
  for t in "$FROM_TAG" "$TO_TAG"; do
    cluster_ok "$t" || { err "集群 '$t' 未在注册表里正确定义（$CLUSTER_CONF）—— 可用: $(registry_tags | paste -sd' ' -)"; return 1; }
  done

  # 1) 本机必须是目标集群控制面
  local lfp; lfp="$(local_cafp)"
  if [[ -n "$lfp" && "$lfp" == "$(c_cafp "$TO_TAG")" ]]; then ok "本机 = 目标集群 $TO_TAG（CA $(echo "$lfp" | cut -c1-12)…）"
  else err "本机 CA 指纹(${lfp:-无}) ≠ 目标集群 $TO_TAG：请到 $TO_TAG 的控制面 $(c_master "$TO_TAG") 上执行"; rc=1; fi

  # 2) 源控制面可达且 CA 与注册表一致
  local scp sfp; scp="$(c_master "$FROM_TAG")"; sfp="$(remote_cafp "$scp")"
  if [[ -n "$sfp" && "$sfp" == "$(c_cafp "$FROM_TAG")" ]]; then ok "源控制面 $scp 可达，CA 指纹与注册表一致"
  else err "源控制面 $scp CA 指纹(${sfp:-不可达}) ≠ 注册表（CA 轮换过？先核对 $CLUSTER_CONF）"; rc=1; fi

  # 3) 节点可达 + 当前位置（resume 时节点可能正处于 limbo 或已在目标集群）
  if ! resolve_node "$1"; then err "无法解析节点 $1（SSH 不通或源集群无此 node）"; return 1; fi
  local nfp; nfp="$(remote_cafp "$NODE_IP")"
  local resuming=0; [[ -n "$RESUME_FROM" ]] && resuming=1
  if [[ -n "$nfp" && "$nfp" == "$(c_cafp "$FROM_TAG")" ]]; then ok "节点 $NODE_NAME($NODE_IP) 当前属于 $FROM_TAG"
  elif [[ -n "$nfp" && "$nfp" == "$(c_cafp "$TO_TAG")" ]]; then
    if [[ "$resuming" -eq 1 ]]; then ok "resume：节点 $NODE_NAME 已在 $TO_TAG（join 已完成）"
    else err "节点 $NODE_NAME 已经在 $TO_TAG 里了，无需再迁移"; rc=1; fi
  elif [[ "$resuming" -eq 1 ]]; then ok "resume：节点 $NODE_NAME 已脱离 $FROM_TAG（limbo 状态，符合中途失败后的预期）"
  else err "节点 $NODE_NAME CA 指纹(${nfp:-读不到}) ≠ $FROM_TAG：它不在你指定的源集群里"; rc=1; fi

  # 4) 源集群里 node 对象
  local so; so="$(srv_kc "$scp" "get node $NODE_NAME -o name")"
  if [[ "$so" == "node/$NODE_NAME" ]]; then
    if [[ "$resuming" -eq 1 && "$nfp" != "$(c_cafp "$FROM_TAG")" ]]; then warn "resume：源集群仍有 node 对象 $NODE_NAME（cleanup 可能未完成）"
    else ok "源集群存在 node 对象 $NODE_NAME"; fi
  elif [[ "$resuming" -eq 1 ]]; then ok "resume：源集群已无 node 对象 $NODE_NAME（cleanup 已完成）"
  else warn "源集群没有 node 对象 $NODE_NAME（继续；cleanup 会跳过）"; fi

  # 5) 节点上除 DaemonSet / 镜像 Pod 外无负载（resume 时 kubelet 本就该是停的，跳过）
  if [[ "$resuming" -eq 1 ]]; then
    info "resume：跳过“节点负载”检查（kubelet 预期处于停止/刚启动状态）"
  else
  local wl
  wl="$(srv_kc "$scp" "get pod -A --field-selector spec.nodeName=$NODE_NAME -o json" \
        | jq -r '.items[]? | select(((.metadata.ownerReferences // []) | map(.kind) | (index("DaemonSet") or index("Node"))) | not) | "\(.metadata.namespace)/\(.metadata.name)"' 2>/dev/null)"
  if [[ -z "$wl" ]]; then ok "节点上只有 DaemonSet / 镜像 Pod"
  elif [[ "$FORCE" -eq 1 ]]; then warn "节点上有非 DaemonSet 负载（--force 放行）："; printf '        %s\n' $wl
  else err "节点上有非 DaemonSet 负载，迁移会打断它们（确认可接受再加 --force）："; printf '        %s\n' $wl; rc=1; fi
  fi

  # 6) 版本可互换
  local nver tver
  nver="$(node_root "$NODE_IP" 'kubelet --version | awk "{print \$2}"; containerd --version | awk "{print \$4}"; runc --version | head -1 | awk "{print \$3}"' | paste -sd' ' -)"
  tver="$(printf '%s\n' "$(kubelet --version 2>/dev/null | awk '{print $2}')" "$(containerd --version 2>/dev/null | awk '{print $4}')" "$(runc --version 2>/dev/null | head -1 | awk '{print $3}')" | paste -sd' ' -)"
  if [[ -n "$nver" && "$nver" == "$tver" ]]; then ok "kubelet/containerd/runc 版本与目标集群一致：$nver"
  elif [[ "$ALLOW_SKEW" -eq 1 ]]; then warn "版本不一致（--allow-skew 放行）：节点=$nver 目标=$tver"
  else err "版本不一致：节点=$nver 目标=$tver（跨集群平移要求可互换；确认后加 --allow-skew）"; rc=1; fi

  # 7) 节点磁盘 / 工具 / 本机 kubectl
  local avail; avail="$(node_root "$NODE_IP" "df -Pm / | awk 'NR==2{print \$4}'")"
  if [[ -n "$avail" && "$avail" -ge 2048 ]]; then ok "节点根分区余量 ${avail}MB（≥2048MB）"; else err "节点根分区余量不足（${avail:-未知}MB）"; rc=1; fi
  if node_root "$NODE_IP" "test -x $JOIN"; then ok "节点侧 $JOIN_SCRIPT_NAME 就位"; else err "节点缺少 $JOIN"; rc=1; fi
  if [[ -x "$ADMIN" ]]; then ok "本机 $ADMIN_SCRIPT_NAME 就位"; else err "本机缺少 $ADMIN"; rc=1; fi
  if [[ "$(kubectl get --raw=/readyz 2>/dev/null)" == "ok" ]]; then ok "本机 kubectl 可访问目标集群（readyz=ok）"; else err "本机 kubectl 无法访问目标集群（KUBECONFIG?）"; rc=1; fi

  # 8) 目标集群残留对象门禁：A′ 只能保证“源侧干净”，目标侧若有历史残骸就会被沿用
  local tn cn
  tn="$(kubectl get node "$NODE_NAME" -o name 2>/dev/null)"
  cn="$(kubectl get ciliumnode "$NODE_NAME" -o name 2>/dev/null)"
  if [[ -n "$tn" || -n "$cn" ]]; then
    warn "目标集群 $TO_TAG 已存在该节点的残留对象：${tn:-（无 Node）} ${cn:-（无 CiliumNode）}"
    kubectl get node "$NODE_NAME" -o custom-columns=NAME:.metadata.name,CREATED:.metadata.creationTimestamp,PODCIDR:.spec.podCIDR --no-headers 2>/dev/null | sed 's/^/        /'
    if [[ -n "$cn" ]]; then
      local cipam; cipam="$(kubectl get ciliumnode "$NODE_NAME" -o jsonpath='{.spec.ipam.podCIDRs}' 2>/dev/null)"
      warn "  CiliumNode IPAM=$cipam（Cilium 实际按此块分 IP；可能与上面 Node 的 podCIDR 不一致）"
    fi
    warn "  风险：沿用旧对象会保留旧 podCIDR/标签/污点，并与 CiliumNode 里的旧 IPAM 分配脱节"
    if [[ "$DRY_RUN" -eq 1 ]]; then
      info "  plan：真实执行时需 --clean-target（先删干净再加入）或 --force（明确接受沿用）"
    elif [[ "$CLEAN_TARGET" -eq 1 ]]; then
      kubectl delete node "$NODE_NAME" --wait=false >/dev/null 2>&1 && ok "  --clean-target：已删除残留 Node 对象"
      kubectl delete ciliumnode "$NODE_NAME" >/dev/null 2>&1 && ok "  --clean-target：已删除残留 CiliumNode 对象"
      sleep 3
      tn="$(kubectl get node "$NODE_NAME" -o name 2>/dev/null)"; cn="$(kubectl get ciliumnode "$NODE_NAME" -o name 2>/dev/null)"
      [[ -z "$tn" && -z "$cn" ]] && ok "目标集群已清干净，将新建 Node/CiliumNode" || { err "清理未生效（$tn $cn）"; rc=1; }
    elif [[ "$FORCE" -eq 1 ]]; then warn "  --force：沿用旧对象继续"
    else err "拒绝继续：加 --clean-target 清掉残留对象（推荐），或 --force 明确接受沿用"; rc=1; fi
  else ok "目标集群无同名残留对象（将新建 Node + CiliumNode，podCIDR 全新分配）"; fi

  if [[ -x "$ADMIN" && "$rc" -eq 0 ]]; then
    "$ADMIN" precheck "$NODE_NAME" 2>&1 | tail -10 | sed 's/^/    /' || true
  fi
  return $rc
}

# ---------- 步骤 ----------
s_snapshot() {
  local out snap
  out="$(node_root_e "$NODE_IP" "$JOIN snapshot pre-move")"
  printf '%s\n' "$out" | sed 's/^/    /'
  snap="$(printf '%s\n' "$out" | grep -oE '/[^ ]*/rollback-pre-move-[0-9]{8}-[0-9]{6}' | tail -1)"
  [[ -n "$snap" ]] || { err "未能解析快照目录"; return 1; }
  job_set SNAPSHOT "$snap"
  ok "回滚锚点: $snap"
}

s_target_prep() {
  sub "push-config（只推节点 $TOOLS_DIR/staging，无副作用）"
  "$ADMIN" push-config "$NODE_IP" >/dev/null 2>&1 || { "$ADMIN" push-config "$NODE_IP"; return 1; }
  ok "运行时配置已推送到节点 staging"
  sub "token（并校验 CA hash 属于 $TO_TAG）"
  "$ADMIN" token --ttl 24h >/dev/null 2>&1 || return 1
  local envf; envf="$(ls -1t "$TOOLS_DIR"/join-env-*.sh 2>/dev/null | head -1)"
  [[ -n "$envf" ]] || { err "找不到 join-env-*.sh"; return 1; }
  local hash; hash="$(sed -n 's/^JOIN_TOKEN_CACERT_HASH=//p' "$envf" | head -1)"
  [[ -n "$hash" ]] || { err "join-env 缺少 JOIN_TOKEN_CACERT_HASH: $envf"; return 1; }
  if [[ "${hash#sha256:}" != "$(c_cafp "$TO_TAG")" ]]; then err "token 的 CA hash 不属于 $TO_TAG（取错集群？）：$envf"; return 1; fi
  job_set JOIN_ENV "$envf"
  ok "token 已生成并校验（CA hash 与 $TO_TAG 一致；明文不落日志）: $(basename "$envf")"
}

s_source_cleanup() {
  local scp; scp="$(c_master "$FROM_TAG")"
  sub "源控制面 $scp：cleanup $NODE_NAME --yes"
  ssh "${SSH_OPTS[@]}" "root@$scp" "$ADMIN cleanup '$NODE_NAME' --yes" 2>&1 | sed 's/^/    /' || true
  if [[ -z "$(srv_kc "$scp" "get node $NODE_NAME -o name")" ]]; then ok "源集群已无 node 对象 $NODE_NAME"
  else err "源集群仍有 node 对象 $NODE_NAME"; return 1; fi
  local cn; cn="$(srv_kc "$scp" "get ciliumnode $NODE_NAME -o name")"
  if [[ -z "$cn" ]]; then ok "源集群 CiliumNode 已回收（IPAM 分配随之释放）"
  else warn "源集群 CiliumNode 仍在（$cn）：不影响本次 join，但源侧可能暂留旧 IPAM 分配"; fi
}

s_detach() {
  sub "节点：detach（停 kubelet → 清运行时残留 → 归档旧身份）"
  node_root_e "$NODE_IP" "$JOIN detach" | sed 's/^/    /'
  local act; act="$(node_root "$NODE_IP" 'systemctl is-active kubelet 2>/dev/null || true')"
  [[ "$act" != "active" ]] || { err "kubelet 仍在运行"; return 1; }
  ok "门禁：kubelet 已停止"
  if node_root "$NODE_IP" 'test -f /etc/kubernetes/kubelet.conf'; then err "旧身份 kubelet.conf 仍在（join 会命中 preflight）"; return 1; fi
  ok "门禁：旧身份已归档（kubelet.conf 已移走）"
  local n; n="$(node_root "$NODE_IP" 'crictl --runtime-endpoint unix:///run/containerd/containerd.sock ps -q 2>/dev/null | wc -l')"
  [[ "${n:-1}" -eq 0 ]] && ok "门禁：容器已清空" || warn "仍有 ${n} 个容器"
}

s_render_proxy() {
  sub "目标侧 render-proxy（会 restart kubelet ⇒ 必须在上一步之后）"
  node_root "$NODE_IP" 'systemctl is-active --quiet kubelet' && { err "kubelet 在运行，拒绝下发代理（会串集群）"; return 1; }
  node_root "$NODE_IP" 'test -f /etc/kubernetes/kubelet.conf' && { err "旧身份仍在，拒绝下发代理"; return 1; }
  ok "门禁：kubelet 已停 且 旧身份已归档"
  "$ADMIN" render-proxy "$NODE_IP" >/dev/null 2>&1 || { "$ADMIN" render-proxy "$NODE_IP"; return 1; }
  local ups want; ups="$(node_root "$NODE_IP" 'grep -oE "server [0-9.]+:6443" /etc/nginx/nginx.conf | awk "{print \$2}" | cut -d: -f1 | paste -sd" " -')"
  want="$(c_cps "$TO_TAG")"
  [[ "$ups" == "$want" ]] && ok "门禁：节点代理 upstream = $ups（目标集群控制面）" || { err "代理 upstream=$ups ≠ 期望 $want"; return 1; }
}

s_join() {
  local envf; envf="$(job_meta "$JOB_ID" JOIN_ENV)"
  [[ -r "$envf" ]] || { err "join-env 丢失: ${envf:-空}"; return 1; }
  local m; m="$(c_master "$TO_TAG")"
  local remote_env="/root/tools/.join-env-${JOB_ID}.sh"
  sub "节点：kubeadm join（MASTER=$m SERVER_OVERRIDE=localhost:6443）"
  # token 不进程命令行：先以 0600 下发到节点，source 完立即删除
  scp -q "${SSH_OPTS[@]}" "$envf" "root@$NODE_IP:$remote_env" || { err "下发 join-env 到节点失败"; return 1; }
  node_root "$NODE_IP" "chmod 600 '$remote_env'"
  ok "join-env 已下发节点（0600，${remote_env##*/}）"
  local out rc
  out="$(node_root_e "$NODE_IP" "set -a; . '$remote_env'; set +a; rc=0; MASTER='$m' SERVER_OVERRIDE=localhost:6443 ASSUME_YES=1 '$JOIN' join || rc=\$?; rm -f '$remote_env'; exit \$rc")"
  rc=$?
  printf '%s\n' "$out" | sed 's/^/    /'
  if [[ "$rc" -ne 0 ]]; then
    err "join 失败（rc=$rc），节点 kubelet 最近日志："
    node_root_e "$NODE_IP" 'journalctl -u kubelet -n 25 --no-pager 2>/dev/null | tail -25' | sed 's/^/      | /'
    return 1
  fi
  local nfp; nfp="$(remote_cafp "$NODE_IP")"
  [[ "$nfp" == "$(c_cafp "$TO_TAG")" ]] || { err "节点 CA(${nfp:-读不到}) ≠ 目标集群 CA：join 后身份不对"; return 1; }
  ok "门禁：节点身份已切换为 $TO_TAG（CA $(echo "$nfp" | cut -c1-12)…）"
}

s_verify() {
  sub "watch：等待 $NODE_NAME 在 $TO_TAG Ready（最长 ${WAIT_TIMEOUT}s）"
  "$ADMIN" watch "$NODE_NAME" --timeout "$WAIT_TIMEOUT" 2>&1 | tail -18 | sed 's/^/    /'
  [[ "${PIPESTATUS[0]}" -eq 0 ]] || { err "watch 超时未 Ready"; return 1; }
  sub "节点侧自检"
  node_root_e "$NODE_IP" "MASTER='$(c_master "$TO_TAG")' $JOIN verify" | sed 's/^/    /'
  sub "控制面 verify"
  "$ADMIN" verify "$NODE_NAME" 2>&1 | tail -22 | sed 's/^/    /' || true
  local st; st="$(kubectl get node "$NODE_NAME" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)"
  [[ "$st" == "True" ]] || { err "目标集群里 $NODE_NAME 未 Ready（当前 '$st'）"; return 1; }
  ok "门禁：$NODE_NAME 在 $TO_TAG 中 Ready"
}

# ---------- 单节点迁移 ----------
move_one() { # $1 = ip|name
  NODE_IP=""; NODE_NAME=""; FAILED_STEP=""
  step "迁移 $1 ：$FROM_TAG → $TO_TAG $( [[ $DRY_RUN -eq 1 ]] && echo '［dry-run］' )"
  preflight "$1" || { err "preflight 未通过：未做任何改动"; return 1; }

  if [[ $DRY_RUN -eq 1 ]]; then
    cat <<EOF

  ${BOLD}将执行（dry-run，不改动任何东西）${NC}
    1) 节点 $NODE_NAME($NODE_IP) : $JOIN_SCRIPT_NAME snapshot pre-move
    2) 本机（$TO_TAG）           : $ADMIN_SCRIPT_NAME push-config $NODE_IP ; token --ttl 24h
    3) 源控制面 $(c_master "$FROM_TAG")   : $ADMIN_SCRIPT_NAME cleanup $NODE_NAME --yes
    4) 节点 $NODE_NAME($NODE_IP) : $JOIN_SCRIPT_NAME detach
    5) 本机（$TO_TAG）           : $ADMIN_SCRIPT_NAME render-proxy $NODE_IP
    6) 节点 $NODE_NAME($NODE_IP) : MASTER=$(c_master "$TO_TAG") SERVER_OVERRIDE=localhost:6443 $JOIN_SCRIPT_NAME join
    7) 本机（$TO_TAG）           : watch $NODE_NAME --timeout $WAIT_TIMEOUT ; verify ；节点 verify
  台账目录（实际执行时创建）: $JOB_DIR/<jobid>
EOF
    return 0
  fi

  if [[ -n "$RESUME_JOB" ]]; then JOB_ID="$RESUME_JOB"; JOB_PATH="$JOB_DIR/$JOB_ID"; job_set STATE running
  else job_new; fi
  local t0_all; t0_all="$(date +%s)"
  local -a STEPS=(snapshot target-prep source-cleanup detach render-proxy join verify)
  local -A FN=( [snapshot]=s_snapshot [target-prep]=s_target_prep [source-cleanup]=s_source_cleanup \
                [detach]=s_detach [render-proxy]=s_render_proxy [join]=s_join [verify]=s_verify )
  local s t0 t1 rc=0 skip="$RESUME_FROM"
  for s in "${STEPS[@]}"; do
    if [[ -n "$skip" ]]; then
      if [[ "$s" == "$skip" ]]; then skip=""; else info "跳过（台账已完成）: $s"; continue; fi
    fi
    step "[$s]"
    t0="$(date +%s)"
    if "${FN[$s]}"; then
      t1="$(date +%s)"; job_step_done "$s" 0 $((t1-t0)); ok "$s 完成（$((t1-t0))s）"
    else
      t1="$(date +%s)"; job_step_done "$s" 1 $((t1-t0)); FAILED_STEP="$s"
      job_set STATE "failed@$s"; job_set FAILED_AT "$(date '+%F %T')"
      err "$s 失败（$((t1-t0))s）"
      print_recovery "$s"
      rc=1; break
    fi
  done
  local total=$(( $(date +%s) - t0_all ))

  if [[ $rc -eq 0 ]]; then
    job_set STATE done; job_set FINISHED "$(date '+%F %T')"; job_set SECS "$total"
    step "完成：$NODE_NAME 已加入 $TO_TAG（总 ${total}s）"
    info "台账: $JOB_PATH"
    info "后续: ①目标集群 NFD 会重贴 node-pool 标签；②把源集群($FROM_TAG) inventory 里该节点注释掉，避免 scale.yml 拉回"
  else
    if [[ "$AUTO_ROLLBACK" -eq 1 ]]; then
      case "$FAILED_STEP" in source-cleanup|detach|render-proxy|join|verify)
        warn "--auto-rollback：进入破坏性阶段后失败，自动回滚到 $FROM_TAG"
        NODE_NAME="$(job_meta "$JOB_ID" NODE_NAME)"; NODE_IP="$(job_meta "$JOB_ID" NODE_IP)"
        rollback_one ;;
      esac
    fi
  fi
  return $rc
}

print_recovery() { # $1=失败步
  printf '\n%s恢复建议%s\n' "$BOLD" "$NC"
  case "$1" in
    snapshot|target-prep)
      printf '  * 尚未进入破坏性阶段：节点仍在 %s 正常运行，直接重试即可\n' "$FROM_TAG"
      printf '    %s move --from %s --to %s --node %s --yes\n' "$SCRIPT_NAME" "$FROM_TAG" "$TO_TAG" "$NODE_IP" ;;
    *)
      printf '  * 已进入破坏性阶段，二选一：\n'
      printf '    续跑: %s resume --job %s --yes\n' "$SCRIPT_NAME" "$JOB_ID"
      printf '    回滚: %s rollback --job %s --yes    （快照 %s）\n' "$SCRIPT_NAME" "$JOB_ID" "$(job_meta "$JOB_ID" SNAPSHOT)" ;;
  esac
}

rollback_one() {
  local snap node from ip
  snap="$(job_meta "$JOB_ID" SNAPSHOT)"; node="$(job_meta "$JOB_ID" NODE_NAME)"
  from="$(job_meta "$JOB_ID" FROM)";   ip="$(job_meta "$JOB_ID" NODE_IP)"
  step "回滚 $node($ip) → $from（快照 ${snap:-无}）"
  if [[ -n "$snap" ]] && node_root "$ip" "test -d '$snap'"; then
    node_root_e "$ip" "'$JOIN' rollback '$snap'" | sed 's/^/    /'
    ok "节点侧已恢复快照身份并启动 kubelet"
  else
    warn "节点侧没有可用快照（${snap:-空}）：需人工用 $JOIN join 重新加入 $from"
  fi
  if kubectl get node "$node" >/dev/null 2>&1; then
    kubectl delete node "$node" >/dev/null 2>&1 && ok "已删除目标集群里的 node 对象 $node"
  fi
  info "在 $from 控制面确认： $ADMIN_SCRIPT_NAME watch $node --timeout 300"
  job_set STATE "rolled-back"
}

# ---------- 入口 ----------
main() {
  mkdir -p "$TOOLS_DIR" "$LOG_DIR" "$JOB_DIR" 2>/dev/null || true
  local cmd="${1:-help}"; shift || true

  if [[ "$cmd" == "clusters" ]]; then
    registry_validate || { err "注册表有错，请先修正 $CLUSTER_CONF"; return 1; }
    printf '%-8s %-16s %-34s %s\n' TAG MASTER CP_IPS CA_FP
    local t
    for t in $(registry_tags); do printf '%-8s %-16s %-34s %s\n' "$t" "$(c_master "$t")" "$(c_cps "$t")" "$(c_cafp "$t")"; done
    info "来源: $( [[ -r "$CLUSTER_CONF" ]] && echo "$CLUSTER_CONF" || echo '内置默认' )"
    return 0
  fi

  local jid=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --from) FROM_TAG="$2"; shift 2 ;;
      --to)   TO_TAG="$2"; shift 2 ;;
      --node) IFS=',' read -r -a _n <<<"$2"; NODES+=("${_n[@]}"); shift 2 ;;
      --job)  jid="$2"; shift 2 ;;
      --timeout) WAIT_TIMEOUT="$2"; shift 2 ;;
      --yes|-y) ASSUME_YES=1; shift ;;
      --dry-run) DRY_RUN=1; shift ;;
      --force) FORCE=1; shift ;;
      --clean-target) CLEAN_TARGET=1; shift ;;
      --allow-skew) ALLOW_SKEW=1; shift ;;
      --continue) CONT_ON_ERR=1; shift ;;
      --auto-rollback) AUTO_ROLLBACK=1; shift ;;
      -h|--help) usage; return 0 ;;
      *) usage; exit 2 ;;
    esac
  done

  case "$cmd" in
    status)
      local p; p="$(job_path "$jid")"
      [[ -n "$p" && -d "$p" ]] || die "找不到作业（$JOB_DIR）"
      step "作业 $(basename "$p")"; sed 's/^/  /' "$p/meta"
      if [[ -f "$p/steps.log" ]]; then info "步骤:"; awk '{printf "    %-16s %s %s\n",$1,$2,$3}' "$p/steps.log"; fi
      return 0 ;;
    rollback)
      local p; p="$(job_path "$jid")"
      [[ -n "$p" && -d "$p" ]] || die "找不到作业"
      JOB_PATH="$p"; JOB_ID="$(basename "$p")"
      [[ "$ASSUME_YES" -eq 1 ]] || die "回滚是破坏性操作，请加 --yes"
      rollback_one; return 0 ;;
    plan|move|resume) ;;
    *) usage; exit 2 ;;
  esac

  # 注意：exec 上的重定向是持久的——写成 exec 9>"$L" 2>/dev/null 会把整个脚本的 fd 2 永久丟掉
  { exec 9>"$LOCK_FILE"; } 2>/dev/null || true
  flock -n 9 2>/dev/null || die "已有迁移作业在运行（$LOCK_FILE）"

  if [[ "$cmd" == "resume" ]]; then
    local p; p="$(job_path "$jid")"
    [[ -n "$p" && -d "$p" ]] || die "找不到作业（$JOB_DIR）"
    JOB_PATH="$p"; JOB_ID="$(basename "$p")"
    FROM_TAG="$(job_meta "$JOB_ID" FROM)"; TO_TAG="$(job_meta "$JOB_ID" TO)"
    local rs bad="" st
    for rs in snapshot target-prep source-cleanup detach render-proxy join verify; do
      st="$(awk -v S="$rs" '$1==S{print $2}' "$p/steps.log" 2>/dev/null | tail -1)"
      [[ "$st" == "rc=0" ]] || { bad="$rs"; break; }
    done
    RESUME_FROM="${bad:-verify}"
    RESUME_JOB="$JOB_ID"
    NODES=("$(job_meta "$JOB_ID" NODE_IP)")
    info "resume 作业 $JOB_ID（首个未成功步骤: ${bad:-无，全部已完成}）→ 从 ${RESUME_FROM} 继续"
  fi

  [[ ${#NODES[@]} -gt 0 ]] || die "必须指定 --node <ip|name>"
  [[ "$cmd" == "plan" ]] && DRY_RUN=1
  if [[ "$cmd" == "move" && "$DRY_RUN" -eq 0 && "$ASSUME_YES" -eq 0 ]]; then
    die "move 会摘除并重建节点身份，请确认后加 --yes（或先用 plan 看计划）"
  fi

  local fail=0
  for ip in "${NODES[@]}"; do
    move_one "$ip" || { fail=1; [[ "$CONT_ON_ERR" -eq 0 ]] && break; }
  done
  [[ "$fail" -eq 0 ]] || exit 1
}

case "${1:-help}" in
  status|clusters|help|-h|--help) main "$@" ;;
  *)
    RUN_LOG="$LOG_DIR/move-$(date +%Y%m%d-%H%M%S)-${1:-run}.log"
    main "$@" 2>&1 | tee -a "$RUN_LOG"
    exit "${PIPESTATUS[0]}" ;;
esac
