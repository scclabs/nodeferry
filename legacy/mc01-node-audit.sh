#!/usr/bin/env bash
# mc01-node-audit.sh —— 跨集群**只读**巡检（无副作用，可安全挂 systemd timer）
#
# 设计取向：
#   1) 只读：不写任何集群/节点状态，出错也只报不改 —— 故可无人值守定时跑。
#   2) 自包含：与 mc01-node-move.sh 共用 mc01-clusters.conf 的**格式**，但不共享 lib 文件
#      —— 运维脚本一旦"半更新"就会互相破坏，独立部署更稳。
#   3) 只报"会导致迁移失败或静默错配"的东西：注册表漂移、CA 轮换、版本分叉、证书到期、
#      代理指向错集群、节点双归属、磁盘/备份堆积。
#
# 用法：mc01-node-audit.sh [--quiet] [--node <ip>[,<ip>...]] [--no-node-ssh]
#   退出码：0 = 无 FAIL；1 = 有 FAIL（便于 systemd/cron 告警）
set -uo pipefail

TOOLS_DIR="${TOOLS_DIR:-/root/tools}"
CLUSTER_CONF="${CLUSTER_CONF:-$TOOLS_DIR/mc01-clusters.conf}"
REG_FALLBACK_TAGS="maas mlops"
REG_LINE_RE='^[A-Za-z0-9_.-]+\|[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+\|[0-9. ]+\|[0-9a-fA-F]{64}$'
SSH_OPTS=(-n -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=8 -o LogLevel=ERROR)
# -n 必须有：ssh 默认会吞掉自己的 stdin，在 while read ... done < <(...) 里会只跑第一个节点
KC=(--request-timeout=10s)
CERT_WARN_DAYS=30
CERT_FAIL_DAYS=7
MIN_DISK_MB=2048

QUIET=0; ONLY_NODES=""; NO_NODE_SSH=0
PASS=0; WARN=0; FAIL=0
RED=$'\033[31m'; YEL=$'\033[33m'; GRN=$'\033[32m'; CYA=$'\033[36m'; NC=$'\033[0m'

ok()   { PASS=$((PASS+1)); [[ $QUIET -eq 1 ]] || printf '  %s[ OK ]%s %s\n' "$GRN" "$NC" "$*"; }
warn() { WARN=$((WARN+1)); printf '  %s[WARN]%s %s\n' "$YEL" "$NC" "$*"; }
bad()  { FAIL=$((FAIL+1)); printf '  %s[FAIL]%s %s\n' "$RED" "$NC" "$*"; }
info() { [[ $QUIET -eq 1 ]] || printf '  %s[INFO]%s %s\n' "$CYA" "$NC" "$*"; }
sec()  { [[ $QUIET -eq 1 ]] || printf '\n--- %s ---\n' "$*"; }

# ---------------- 注册表（与 move 脚本同格式；带空格/注释也容忍） ----------------
registry_rows() {
  [[ -r "$CLUSTER_CONF" ]] || return 1
  local ln
  while IFS= read -r ln || [[ -n "$ln" ]]; do
    ln="${ln%%#*}"
    ln="$(printf '%s' "$ln" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//; s/[[:space:]]*|[[:space:]]*/|/g')"
    [[ -n "$ln" ]] && printf '%s\n' "$ln"
  done <"$CLUSTER_CONF"
}
registry_tags() {
  if [[ -r "$CLUSTER_CONF" ]]; then registry_rows | cut -d'|' -f1; else printf '%s\n' $REG_FALLBACK_TAGS; fi
}
reg_field() { # $1=tag $2=列号
  local row=""
  [[ -r "$CLUSTER_CONF" ]] && row="$(registry_rows | awk -F'|' -v t="$1" '$1==t{print; exit}')"
  [[ -n "$row" ]] && printf '%s\n' "$row" | cut -d'|' -f"$2"
  return 0
}
reg_master() { reg_field "$1" 2; }
reg_cps()    { reg_field "$1" 3; }
reg_cafp()   { reg_field "$1" 4; }

chk_registry() {
  sec "注册表 $CLUSTER_CONF"
  if [[ ! -r "$CLUSTER_CONF" ]]; then
    warn "注册表文件不存在，使用内置默认（仅 maas/mlops）：$REG_FALLBACK_TAGS"
    return 0
  fi
  local n=0 bad_n=0 seen=" " ln tag raw
  while IFS= read -r ln || [[ -n "$ln" ]]; do
    n=$((n+1)); raw="$ln"
    ln="${ln%%#*}"; ln="$(printf '%s' "$ln" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//; s/[[:space:]]*|[[:space:]]*/|/g')"
    [[ -z "$ln" ]] && continue
    if ! [[ "$ln" =~ $REG_LINE_RE ]]; then bad "格式错误 $CLUSTER_CONF:$n → $raw"; bad_n=$((bad_n+1)); continue; fi
    tag="${ln%%|*}"
    [[ "$seen" == *" $tag "* ]] && { bad "tag 重复: $tag（第 $n 行）"; bad_n=$((bad_n+1)); }
    seen="$seen$tag "
  done <"$CLUSTER_CONF"
  [[ $bad_n -eq 0 ]] && ok "格式与 tag 唯一性正常（$(( $(registry_rows | wc -l) )) 个集群）"
}

# ---------------- 集群侧（控制面只读） ----------------
kc() { # $1=master，其余为 kubectl 参数；自动兜底 KUBECONFIG
  # 逐参 printf %q：直接 $* 拼接会丢掉 jsonpath 里的引号，导致静默空结果（踩过）
  local m="$1"; shift
  local q="" a
  for a in "$@"; do q+=" $(printf '%q' "$a")"; done
  ssh "${SSH_OPTS[@]}" "root@$m" "kubectl ${KC[*]}$q 2>/dev/null || KUBECONFIG=/etc/kubernetes/admin.conf kubectl ${KC[*]}$q 2>/dev/null"
}
master_cafp() { # 控制面上的集群 CA 指纹
  ssh "${SSH_OPTS[@]}" "root@$1" 'openssl x509 -in /etc/kubernetes/ssl/ca.crt -noout -pubkey 2>/dev/null | openssl pkey -pubin -outform der 2>/dev/null | sha256sum | cut -d" " -f1' 2>/dev/null
}

chk_cluster() { # $1=tag
  local tag="$1" m cps want got vz rz n total notready
  m="$(reg_master "$tag")"; cps="$(reg_cps "$tag")"; want="$(reg_cafp "$tag")"
  sec "集群 $tag（控制面 $m）"
  if [[ -z "$m" || -z "$cps" || -z "$want" ]]; then bad "注册表里 $tag 定义不完整（master/cps/ca_fp）"; return 0; fi

  if ! ssh "${SSH_OPTS[@]}" "root@$m" true 2>/dev/null; then bad "控制面 $m 不可达（SSH）"; return 0; fi
  ok "控制面 $m 可达"

  got="$(master_cafp "$m")"
  if [[ -z "$got" ]]; then
    bad "$m 上读不到 /etc/kubernetes/ssl/ca.crt"
  elif [[ "$got" != "$want" ]]; then
    bad "CA 指纹与注册表不一致：实际 ${got:0:16}… ≠ 注册表 ${want:0:16}…（CA 轮换或注册表过期 ⇒ 迁移必失败）"
  else
    ok "CA 指纹与注册表一致（${want:0:16}…）"
  fi

  [[ "$(kc "$m" get --raw='/readyz')" == "ok" ]] && ok "apiserver readyz=ok" || bad "apiserver readyz 异常"

  if ! kc "$m" get nodes --no-headers >/dev/null 2>&1; then bad "$m 上 kubectl 取节点列表失败"; return 0; fi
  total="$(kc "$m" get nodes --no-headers | wc -l | tr -d ' ')"
  notready="$(kc "$m" get nodes --no-headers | awk '$2!="Ready"{print $1}' | tr '\n' ' ')"
  [[ -n "${notready// /}" ]] && bad "非 Ready 节点: $notready" || ok "全部 $total 个节点 Ready"

  vz="$(kc "$m" get nodes -o jsonpath='{range .items[*]}{.status.nodeInfo.kubeletVersion}{"\n"}{end}' | sort -u | tr '\n' ' ')"
  rz="$(kc "$m" get nodes -o jsonpath='{range .items[*]}{.status.nodeInfo.containerRuntimeVersion}{"\n"}{end}' | sort -u | tr '\n' ' ')"
  [[ "$(wc -w <<<"$vz")" -eq 1 ]] && ok "kubelet 版本唯一: ${vz% }" || warn "kubelet 版本分叉: ${vz% }（迁移前需 --allow-skew 或先对齐）"
  [[ "$(wc -w <<<"$rz")" -eq 1 ]] && ok "容器运行时唯一: ${rz% }" || warn "运行时版本分叉: ${rz% }"

  # 集群内 worker（非控制面）数量
  local w; w="$(kc "$m" get nodes -o json | jq -r '[.items[]|select(.metadata.labels["node-role.kubernetes.io/control-plane"]==null)]|length' 2>/dev/null)"
  info "worker 数: ${w:-?}；控制面 IP: $cps"
}

# ---------------- 节点侧（一次 SSH 拿全部事实） ----------------
node_facts() { # $1=ip → key=value
  ssh "${SSH_OPTS[@]}" "root@$1" '
    echo "kubelet=$(systemctl is-active kubelet 2>/dev/null)"
    echo "cert_end=$(openssl x509 -in /var/lib/kubelet/pki/kubelet-client-current.pem -noout -enddate 2>/dev/null | cut -d= -f2-)"
    echo "upstream=$(grep -hoE "server[[:space:]]+[0-9.]+:6443" /etc/nginx/nginx.conf 2>/dev/null | grep -oE "[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+" | sort -u | tr "\n" ",")"
    echo "ca=$(openssl x509 -in /etc/kubernetes/ssl/ca.crt -noout -pubkey 2>/dev/null | openssl pkey -pubin -outform der 2>/dev/null | sha256sum | cut -d" " -f1)"
    echo "kver=$(kubelet --version 2>/dev/null | awk "{print \$2}")"
    echo "staging_mb=$(du -sm /root/tools/staging 2>/dev/null | cut -f1)"
    echo "identities=$(ls /etc/kubernetes-identities 2>/dev/null | tr "\n" ",")"
  ' 2>/dev/null
}

chk_node() { # $1=ip $2=所在集群 tag（由控制面 Node 归属得出）
  local ip="$1" tag="$2" f kubelet cert_end upstream ca kver staging ids days want_cps
  f="$(node_facts "$ip")"
  if [[ -z "$f" ]]; then bad "$ip（$tag）SSH 不可达"; return 0; fi
  kubelet="$(awk -F= '/^kubelet=/{print $2}' <<<"$f")"
  cert_end="$(awk -F= '/^cert_end=/{sub(/^cert_end=/,"");print}' <<<"$f")"
  upstream="$(awk -F= '/^upstream=/{print $2}' <<<"$f")"
  ca="$(awk -F= '/^ca=/{print $2}' <<<"$f")"
  kver="$(awk -F= '/^kver=/{print $2}' <<<"$f")"
  staging="$(awk -F= '/^staging_mb=/{print $2}' <<<"$f")"
  ids="$(awk -F= '/^identities=/{print $2}' <<<"$f")"
  # 两边都排序后比较：代理渲染顺序与注册表顺序未必一致，直接比对会产生假 FAIL
  want_cps="$(reg_cps "$tag" | tr ' ' '\n' | sort -u | tr '\n' ',' )"

  [[ "$kubelet" == "active" ]] && ok "$ip kubelet active" || bad "$ip kubelet=$kubelet（应 active）"

  if [[ -z "$ca" ]]; then bad "$ip 读不到 /etc/kubernetes/ssl/ca.crt"
  elif [[ "$ca" != "$(reg_cafp "$tag")" ]]; then bad "$ip 的 CA 指纹不属于 $tag（半切换/串集群风险）"
  else ok "$ip CA 指纹属于 $tag"; fi

  if [[ -n "$cert_end" ]]; then
    days=$(( ( $(date -d "$cert_end" +%s 2>/dev/null || echo 0) - $(date +%s) ) / 86400 ))
    if [[ "$days" -lt "$CERT_FAIL_DAYS" ]]; then bad "$ip 客户端证书仅剩 ${days} 天（<${CERT_FAIL_DAYS}）"
    elif [[ "$days" -lt "$CERT_WARN_DAYS" ]]; then warn "$ip 客户端证书剩余 ${days} 天（<${CERT_WARN_DAYS}，需重发）"
    else ok "$ip 客户端证书剩余 ${days} 天"; fi
  else warn "$ip 读不到 kubelet 客户端证书（kubelet-client-current.pem）"; fi

  if [[ -z "$upstream" ]]; then warn "$ip 读不到 nginx upstream"
  # 两边都去尾逗号再比
  elif [[ "${upstream%,}" != "${want_cps%,}" ]]; then bad "$ip 代理 upstream=${upstream%,} ≠ $tag 控制面 ${want_cps%,}（半切换残留，kubelet 会连错集群）"
  else ok "$ip 代理 upstream 指向 $tag 控制面"; fi

  info "$ip kubelet=$kver staging=${staging:-0}MB 双身份库=${ids:-无}"
}

# ---------------- 双归属（同一节点同时被两套集群认为成员） ----------------
chk_dual() {
  sec "节点双归属检查"
  local t names_all="" nm
  for t in $(registry_tags); do
    local m; m="$(reg_master "$t")"; [[ -n "$m" ]] || continue
    while read -r nm; do
      [[ -z "$nm" ]] && continue
      if [[ " $names_all " == *" $nm "* ]]; then
        bad "节点 $nm 同时存在于多套集群（A″ 遗留/清理不彻底 ⇒ 迁移前必须 --clean-target）"
      else
        names_all="$names_all $nm"
      fi
    done < <(kc "$m" get nodes -o name 2>/dev/null | sed 's|node/||')
  done
  [[ -n "${names_all// /}" ]] && ok "已扫描节点:${names_all}"
}

# ---------------- 本机卫生 ----------------
chk_local() {
  sec "本机卫生（$TOOLS_DIR）"
  local avail bsz lsz jn st
  avail="$(df -Pm "$TOOLS_DIR" 2>/dev/null | awk 'NR==2{print $4}')"
  bsz="$(du -sm "$TOOLS_DIR/backup" 2>/dev/null | cut -f1)"
  lsz="$(du -sm "$TOOLS_DIR/logs" 2>/dev/null | cut -f1)"
  jn="$(ls -1d "$TOOLS_DIR/jobs"/*/ 2>/dev/null | grep -vc latest || echo 0)"
  st="$(du -sm "$TOOLS_DIR/staging" 2>/dev/null | cut -f1)"
  if [[ -n "$avail" && "$avail" -lt "$MIN_DISK_MB" ]]; then bad "磁盘余量 ${avail}MB < ${MIN_DISK_MB}MB（迁移会中途失败）"; else ok "磁盘余量 ${avail:-?}MB"; fi
  info "备份 ${bsz:-0}MB / 日志 ${lsz:-0}MB / staging ${st:-0}MB / 台账 ${jn} 个"
  [[ "${bsz:-0}" -gt 5120 ]] && warn "备份已累积 ${bsz}MB，建议清理 $TOOLS_DIR/backup 下旧快照"
  [[ "${st:-0}" -gt 2048 ]] && warn "staging 已累积 ${st}MB，push-config 的旧副本可清理"
  return 0
}

# ---------------- 主流程 ----------------
main() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --quiet|-q) QUIET=1 ;;
      --node) ONLY_NODES="$2"; shift ;;
      --no-node-ssh) NO_NODE_SSH=1 ;;
      -h|--help) sed -n '2,14p' "$0"; return 0 ;;
      *) echo "未知参数: $1（--help）" >&2; return 2 ;;
    esac
    shift
  done

  [[ $QUIET -eq 1 ]] || printf '===== mc01 巡检 %s @ %s =====\n' "$(date '+%F %T')" "$(hostname)"

  chk_registry
  local t
  for t in $(registry_tags); do chk_cluster "$t"; done
  chk_dual

  if [[ $NO_NODE_SSH -eq 0 ]]; then
    sec "节点侧检查"
    local m nm ip want
    for t in $(registry_tags); do
      m="$(reg_master "$t")"; [[ -n "$m" ]] || continue
      # 一次 kubectl 拿全量 worker 的「名 + InternalIP」：只巡检 worker
      # （控制面节点的 kubelet/代理形态不同，套 worker 判据只会产生噪声）
      while IFS=$'\t' read -r nm ip; do
        [[ -z "$nm" ]] && continue
        [[ -z "$ip" ]] && { warn "$nm 无 InternalIP，跳过"; continue; }
        [[ -n "$ONLY_NODES" && ",$ONLY_NODES," != *",$ip,"* ]] && continue
        chk_node "$ip" "$t"
      done < <(kc "$m" get nodes -o json 2>/dev/null | jq -r '.items[] | select(.metadata.labels["node-role.kubernetes.io/control-plane"]==null) | "\(.metadata.name)\t\([.status.addresses[] | select(.type=="InternalIP")][0].address // "")"')
    done
  fi

  chk_local
  printf '\n== 巡检汇总: PASS=%d WARN=%d FAIL=%d ==\n' "$PASS" "$WARN" "$FAIL"
  [[ $FAIL -eq 0 ]] || return 1
  return 0
}

main "$@"
