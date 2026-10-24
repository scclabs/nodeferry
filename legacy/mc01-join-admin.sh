#!/usr/bin/env bash
#===============================================================================
# mc01-join-admin.sh —— 控制面侧：为计算节点接入 mc01 集群做管理与校验
#                     （集群由 kubespray 2.32.0 部署；本脚本不调用 ansible/kubespray）
#
#   运行位置：控制面 192.168.3.31（mn-192-168-3-31）
#   配套脚本：计算节点上的 mc01-node-join.sh
#
# 子命令：
#   status                    集群/节点/CSR/DS/版本/CA 指纹 总览
#   token [--ttl 24h]         生成 join 命令 + 直接可用的 ENV 文件（打印到屏幕并存盘）
#   precheck <name|ip>        join 前检查：同名 node / IP 冲突 / 残留 CSR / token 数量
#   push-config <node-ip>     把 containerd 配置、certs.d、runc、/opt/cni/bin 推到节点暂存区
#   render-proxy <node-ip>    按当前控制面清单重渲染 nginx.conf + nginx-proxy.yml 并下发
#   watch <name> [--timeout N] 等节点 Ready（默认 600s），尾随 DaemonSet 落位情况
#   verify <name>             节点就绪后的全面校验（含 podCIDR / Cilium / kube-proxy / 日志线索）
#   cleanup <name> [--yes]    摘除节点对象与该节点的残留 CSR（join 失败重试前用）
#   help
#
# 典型流程（控制面）：
#   ./mc01-join-admin.sh status
#   ./mc01-join-admin.sh token                 # 得到 JOIN_URL/JOIN_TOKEN/CA hash
#   ./mc01-join-admin.sh push-config 192.168.3.54
#   # ↓ 在节点上执行 prepare && purge && join
#   ./mc01-join-admin.sh watch  cn-192-168-3-54
#   ./mc01-join-admin.sh verify cn-192-168-3-54
#===============================================================================
set -uo pipefail

readonly SCRIPT_VERSION="1.0.0"
TOOLS_DIR="$(cd "$(dirname "$(readlink -f "$0")")" && pwd)"
readonly SCRIPT_NAME="$(basename "$(readlink -f "$0")")"

export KUBECONFIG="${KUBECONFIG:-/root/.kube/config}"
readonly CERT_DIR="${CERT_DIR:-/etc/kubernetes/ssl}"
readonly MASTER_IP="${MASTER_IP:-192.168.3.31}"
readonly NODE_TOOLS_DIR="${NODE_TOOLS_DIR:-/root/tools}"
readonly NGINX_IMAGE_DEFAULT="${NGINX_IMAGE_DEFAULT:-mir.blsc.cn/docker.io/library/nginx:1.30.1-alpine}"
readonly TOKEN_TTL="${TOKEN_TTL:-24h}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=6 -o LogLevel=ERROR)

readonly RED=$'\033[31m' GREEN=$'\033[32m' YELLOW=$'\033[33m' CYAN=$'\033[36m' BOLD=$'\033[1m' NC=$'\033[0m'
log()  { printf '%s\n' "$*"; }
info() { printf "${CYAN}[INFO]${NC} %s\n" "$*"; }
step() { printf "\n${BOLD}== %s ==${NC}\n" "$*"; }
ok()   { printf "  ${GREEN}[ OK ]${NC} %s\n" "$*"; }
warn() { printf "  ${YELLOW}[WARN]${NC} %s\n" "$*"; }
bad()  { printf "  ${RED}[FAIL]${NC} %s\n" "$*"; }
die()  { printf "${RED}[ERROR]${NC} %s\n" "$*" >&2; exit 1; }

kc() { kubectl "$@"; }
ts() { date +%Y%m%d-%H%M%S; }

usage() {
cat <<EOF
${BOLD}${SCRIPT_NAME} v${SCRIPT_VERSION}${NC} —— mc01 集群（kubespray 部署 / 手工 join）控制面工具

用法: [ENV=...] ${SCRIPT_NAME} <子命令> [参数]

子命令:
  status                    集群、节点、CSR、DaemonSet、版本、CA 指纹总览
  token [--ttl 24h]         生成 kubeadm join 命令并输出节点可直接使用的 ENV
  precheck <name|ip>        join 前检查（同名 node / IP 占用 / 残留 CSR / token）
  push-config <node-ip>     推送 containerd 配置+certs.d+runc+/opt/cni/bin 到节点 ${NODE_TOOLS_DIR}/staging
  render-proxy <node-ip>    按当前控制面清单重渲染 nginx.conf + nginx-proxy.yml 并下发到节点
  watch <name> [--timeout N] 等待节点 Ready（默认 600s）
  verify <name>             节点全面校验
  cleanup <name> [--yes]    删除节点对象及其残留 CSR

环境变量:
  KUBECONFIG=${KUBECONFIG}
  CERT_DIR=${CERT_DIR}
  NODE_TOOLS_DIR=${NODE_TOOLS_DIR}
  NGINX_IMAGE_DEFAULT=${NGINX_IMAGE_DEFAULT}
  TOKEN_TTL=${TOKEN_TTL}

示例:
  ${SCRIPT_NAME} status
  ${SCRIPT_NAME} token --ttl 24h
  ${SCRIPT_NAME} push-config 192.168.3.54
  ${SCRIPT_NAME} watch cn-192-168-3-54
  ${SCRIPT_NAME} verify cn-192-168-3-54
EOF
}

need_kubectl() {
  command -v kubectl >/dev/null 2>&1 || die "缺少 kubectl"
  kc cluster-info >/dev/null 2>&1 || die "kubectl 无法访问集群（检查 KUBECONFIG=${KUBECONFIG}）"
}
ca_fp()      { openssl x509 -in "$1" -noout -pubkey 2>/dev/null | openssl pkey -pubin -outform der 2>/dev/null | sha256sum | cut -d' ' -f1; }
cp_ips()     { kc get nodes -l node-role.kubernetes.io/control-plane -o jsonpath='{range .items[*]}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}' 2>/dev/null | sed '/^$/d' | sort -u; }
node_runtime() { kc get node "$1" -o jsonpath='{.status.nodeInfo.containerRuntimeVersion}' 2>/dev/null; }

#===============================================================================
cmd_status() {
  need_kubectl
  step "集群"
  local ep v
  ep="$(kc -n kube-public get cm cluster-info -o jsonpath='{.data.kubeconfig}' 2>/dev/null | awk '/server:/{print $2}')"
  v="$(kc version -o json 2>/dev/null | jq -r '.serverVersion.gitVersion' 2>/dev/null)"
  log "  apiserver(endpoint) = ${ep:-未知}"
  log "  serverVersion       = ${v:-未知}"
  log "  kubectl context     = $(kc config current-context 2>/dev/null)"
  if [[ -r "${CERT_DIR}/ca.crt" ]]; then
    local fp; fp="$(ca_fp "${CERT_DIR}/ca.crt")"
    log "  集群 CA 指纹        = ${fp}"
    log "  （= kubeadm --discovery-token-ca-cert-hash 的值；CA 文件: ${CERT_DIR}/ca.crt）"
  else
    warn "读不到 ${CERT_DIR}/ca.crt"
  fi
  step "控制面清单（worker 的 nginx-proxy upstream 来源）"
  cp_ips | sed 's/^/  /'

  step "节点"
  kc get nodes -o wide

  step "kubelet 关键配置（kube-system/kubelet-config ConfigMap）"
  local cm
  cm="$(kc -n kube-system get cm -o name 2>/dev/null | grep -m1 'kubelet-config' | cut -d/ -f2)"
  if [[ -n "$cm" ]]; then
    log "  ConfigMap: kube-system/${cm}"
    kc -n kube-system get cm "$cm" -o jsonpath='{.data.kubelet}' 2>/dev/null \
      | grep -E 'cgroupDriver|failSwapOn|failCgroupV1|protectKernelDefaults|clusterDNS|maxPods|staticPodPath|serverTLSBootstrap' \
      | sed 's/^/  /'
  else
    warn "未找到 kubelet-config ConfigMap"
  fi

  step "kube-proxy 模式"
  kc -n kube-system get cm kube-proxy -o jsonpath='{.data.config\.conf}' 2>/dev/null | grep -E 'mode:|nodePortAddresses' | sed 's/^/  /'

  step "DaemonSet"
  kc -n kube-system get ds 2>/dev/null

  step "待处理的 CSR（正常应为空）"
  local pend; pend="$(kc get csr --no-headers 2>/dev/null | grep -c Pending || true)"
  if [[ "${pend:-0}" -gt 0 ]]; then
    kc get csr | grep Pending | sed 's/^/  /'
    warn "有 Pending CSR。若是 kubelet-serving 类，用 kubectl certificate approve <name>"
  else
    ok "无 Pending CSR"
  fi

  step "bootstrap token"
  kubeadm token list 2>/dev/null | sed 's/^/  /' || warn "kubeadm token list 失败"
}

#===============================================================================
cmd_token() {
  need_kubectl
  local ttl="$TOKEN_TTL"
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --ttl) ttl="$2"; shift 2 ;;
      *) die "未知参数: $1" ;;
    esac
  done
  step "生成 join 命令（TTL=${ttl}）"
  local out; out="$(kubeadm token create --print-join-command --ttl "$ttl" 2>&1)" || die "生成失败: $out"
  log "  $out"

  local token url hash
  token="$(awk '{for(i=1;i<=NF;i++) if($i=="--token") print $(i+1)}' <<<"$out")"
  url="$(awk '{print $3}' <<<"$out")"
  hash="$(awk '{for(i=1;i<=NF;i++) if($i=="--discovery-token-ca-cert-hash") print $(i+1)}' <<<"$out")"
  [[ -n "$token" && -n "$url" && -n "$hash" ]] || die "解析 join 命令失败，请手工使用上面的输出"

  # 建议用真实控制面 IP（HA 节点逐个可用）；VIP 亦可，但 CA 必须同源
  local join_url="${url}"
  if [[ -r "${CERT_DIR}/ca.crt" ]]; then
    local fp; fp="$(ca_fp "${CERT_DIR}/ca.crt")"
    if [[ "${hash#sha256:}" != "$fp" ]]; then
      bad "join 命令里的 CA hash 与本机 ${CERT_DIR}/ca.crt 不一致（异常！先确认 kubeadm 读的是同一集群 CA）"
    else
      ok "CA hash 与本机集群 CA 一致"
    fi
  fi
  step "给节点用的 ENV（已写入 ${TOOLS_DIR}/join-env-$(date +%Y%m%d).sh）"
  mkdir -p "$TOOLS_DIR"
  local envf="${TOOLS_DIR}/join-env-$(date +%Y%m%d).sh"
  cat >"$envf" <<EOF
# 由 ${SCRIPT_NAME} token 于 $(date '+%F %T') 生成；token 有效期 ${ttl}
JOIN_URL=${join_url}
JOIN_TOKEN=${token}
JOIN_TOKEN_CACERT_HASH=${hash}
EOF
  chmod 600 "$envf"
  info "节点上的用法（先 scp 过去或直接复制）："
  cat <<EOF

  # 在计算节点上：
  set -a; . /root/tools/join-env-$(date +%Y%m%d).sh; set +a
  /root/tools/mc01-node-join.sh purge
  /root/tools/mc01-node-join.sh join
  /root/tools/mc01-node-join.sh verify

  # 或一条命令：
  JOIN_URL=${join_url} JOIN_TOKEN=${token} \\
  JOIN_TOKEN_CACERT_HASH=${hash} \\
  /root/tools/mc01-node-join.sh join

EOF
  info "本机留档: ${envf}"
}

#===============================================================================
cmd_precheck() {
  local target="${1:-}"
  [[ -n "$target" ]] || die "用法: ${SCRIPT_NAME} precheck <node-name|node-ip>"
  need_kubectl
  step "join 前检查: ${target}"
  local name="$target" ip="$target"
  if [[ "$target" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    name=""
    ip="$target"
  fi

  # 1) 同名 node / IP 占用
  local found=0
  if kubectl get node "$target" >/dev/null 2>&1; then
    found=1
    bad "集群里已存在 node 对象 ${target}："
    kc get node "$target" -o wide | sed 's/^/    /'
    info "若确实要重接：${SCRIPT_NAME} cleanup ${target}，并在节点上先 purge/reset"
  fi
  local byip
  byip="$(kc get nodes -o json 2>/dev/null | jq -r --arg ip "$ip" '.items[] | select(.status.addresses[]? | select(.type=="InternalIP" and .value==$ip)) | .metadata.name' 2>/dev/null)"
  if [[ -n "$byip" ]]; then
    found=1
    bad "IP ${ip} 已被 node 占用: ${byip}（同名节点重装/克隆会出现这种情况）"
  fi
  [[ "$found" == "0" ]] && ok "无同名 node、无 IP 占用"

  # 2) 残留 CSR
  local csrs=""
  csrs="$(kc get csr -o json 2>/dev/null | jq -r '.items[] | select(.status.conditions==null or ([.status.conditions[].type]|index("Approved")|not)) | "\(.metadata.name) \(.spec.username) \(.spec.signerName)"' 2>/dev/null || true)"
  if [[ -n "$csrs" ]]; then
    warn "存在未批准 CSR："
    printf '%s\n' "$csrs" | sed 's/^/    /'
  else
    ok "无未批准 CSR"
  fi

  # 3) token 情况
  local n; n="$(kubeadm token list 2>/dev/null | tail -n +2 | wc -l)"
  if [[ "$n" -gt 0 ]]; then
    ok "当前有 ${n} 个有效 token（可 ${SCRIPT_NAME} token 新建）"
  else
    warn "无有效 token → 先 ${SCRIPT_NAME} token"
  fi

  # 4) 集群侧准备度
  kc -n kube-system get ds 2>/dev/null | sed 's/^/  /'
  step "结论"
  if [[ "$found" == "1" ]]; then
    log "  → 需要先: ${SCRIPT_NAME} cleanup <name>；节点侧 /root/tools/mc01-node-join.sh purge"
  else
    log "  → 集群侧就绪，可继续 push-config + 节点侧 join"
  fi
}

#===============================================================================
cmd_push_config() {
  local node="${1:-}"
  [[ -n "$node" ]] || die "用法: ${SCRIPT_NAME} push-config <node-ip>"
  need_kubectl
  step "推送运行时配置到 ${node}:${NODE_TOOLS_DIR}/staging"
  info "内容: etc/containerd/config.toml, etc/containerd/certs.d, opt/cni/bin, usr/local/bin/runc"
  local rc=0
  tar -C / -cf - \
      etc/containerd/config.toml \
      etc/containerd/certs.d \
      opt/cni/bin \
      usr/local/bin/runc 2>/dev/null \
    | ssh "${SSH_OPTS[@]}" "root@${node}" \
        "mkdir -p ${NODE_TOOLS_DIR}/staging && tar -C ${NODE_TOOLS_DIR}/staging -xf - && echo PUSHED" || rc=$?
  if [[ "$rc" -eq 0 ]]; then
    ok "已推送。节点上执行: ${NODE_TOOLS_DIR}/mc01-node-join.sh prepare"
    ssh "${SSH_OPTS[@]}" "root@${node}" "du -sh ${NODE_TOOLS_DIR}/staging; ls ${NODE_TOOLS_DIR}/staging" 2>/dev/null | sed 's/^/  /'
  else
    bad "推送失败（检查免密 SSH: ssh root@${node} hostname）"
    return 1
  fi
}

#===============================================================================
render_nginx_conf() {
  local out="$1" port="${2:-6443}"
  {
    cat <<'EOF'
error_log stderr notice;

worker_processes 2;
worker_rlimit_nofile 65535;
worker_shutdown_timeout 10s;

events {
  multi_accept on;
  use epoll;
  worker_connections 16384;
}

stream {
  upstream kube_apiserver {
    least_conn;
EOF
    local ip
    while read -r ip; do [[ -n "$ip" ]] && printf '    server %s:%s;\n' "$ip" "$port"; done < <(cp_ips)
    cat <<'EOF'
    }

  server {
    listen        127.0.0.1:6443;
    proxy_pass    kube_apiserver;
    proxy_timeout 10m;
    proxy_connect_timeout 1s;
  }
}

http {
  aio threads;
  aio_write on;
  tcp_nopush on;
  tcp_nodelay on;

  keepalive_timeout 5m;
  keepalive_requests 100;
  reset_timedout_connection on;
  server_tokens off;
  autoindex off;

  server {
    listen 8081;
    location /healthz {
      access_log off;
      return 200;
    }
    location /stub_status {
      stub_status on;
      access_log off;
    }
  }
  }
EOF
  } >"$out"
}

render_nginx_pod() {
  local out="$1" image="$2" cfgsum="${3:-}"
  cat >"$out" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: nginx-proxy
  namespace: kube-system
  labels:
    addonmanager.kubernetes.io/mode: Reconcile
    k8s-app: kube-nginx
  annotations:
    nginx-cfg-checksum: "${cfgsum}"
spec:
  hostNetwork: true
  dnsPolicy: ClusterFirstWithHostNet
  nodeSelector:
    kubernetes.io/os: linux
  priority: 2000001000
  priorityClassName: system-node-critical
  containers:
  - name: nginx-proxy
    image: ${image}
    imagePullPolicy: IfNotPresent
    resources:
      requests:
        cpu: 25m
        memory: 32M
    livenessProbe:
      httpGet:
        path: /healthz
        port: 8081
    readinessProbe:
      httpGet:
        path: /healthz
        port: 8081
    volumeMounts:
    - mountPath: /etc/nginx
      name: etc-nginx
      readOnly: true
  volumes:
  - name: etc-nginx
    hostPath:
      path: /etc/nginx
EOF
}

cmd_render_proxy() {
  local node="${1:-}"
  [[ -n "$node" ]] || die "用法: ${SCRIPT_NAME} render-proxy <node-ip>"
  need_kubectl
  step "按当前控制面清单渲染 nginx-proxy"
  cp_ips | sed 's/^/  控制面: /'
  local tmpd; tmpd="$(mktemp -d)"
  render_nginx_conf "${tmpd}/nginx.conf" 6443
  local image="$NGINX_IMAGE_DEFAULT"
  local remote_img
  remote_img="$(ssh "${SSH_OPTS[@]}" "root@${node}" "awk '/image:/{print \$2; exit}' /etc/kubernetes/manifests/nginx-proxy.yml 2>/dev/null" 2>/dev/null)"
  if [[ -n "$remote_img" ]]; then
    image="$remote_img"
    info "沿用节点现有代理镜像: ${image}"
  else
    info "使用默认代理镜像: ${image}"
  fi
  render_nginx_pod "${tmpd}/nginx-proxy.yml" "$image" "$(sha1sum "${tmpd}/nginx.conf" | cut -d' ' -f1)"
  ok "已渲染: ${tmpd}/nginx.conf, ${tmpd}/nginx-proxy.yml"

  step "下发到 ${node}（原文件自动备份）"
  local bdir="/root/tools/backup/proxy-$(ts)"
  ssh "${SSH_OPTS[@]}" "root@${node}" "mkdir -p ${bdir} /etc/nginx /etc/kubernetes/manifests && \
    for f in /etc/nginx/nginx.conf /etc/kubernetes/manifests/nginx-proxy.yml; do [ -f \$f ] && cp -a \$f ${bdir}/; done" || { bad "SSH 失败"; rm -rf "$tmpd"; return 1; }
  scp -q "${SSH_OPTS[@]}" "${tmpd}/nginx.conf" "root@${node}:/etc/nginx/nginx.conf" || { bad "scp nginx.conf 失败"; rm -rf "$tmpd"; return 1; }
  scp -q "${SSH_OPTS[@]}" "${tmpd}/nginx-proxy.yml" "root@${node}:/etc/kubernetes/manifests/nginx-proxy.yml" || { bad "scp nginx-proxy.yml 失败"; rm -rf "$tmpd"; return 1; }
  rm -rf "$tmpd"
  ok "已下发（备份: ${bdir}）"
  info "节点上生效: systemctl restart kubelet（静态 Pod 随之重建）"
  ssh "${SSH_OPTS[@]}" "root@${node}" "systemctl is-active --quiet kubelet && systemctl restart kubelet && echo 'kubelet restarted' || echo 'kubelet 未运行，join 后自动生效'" 2>/dev/null | sed 's/^/  /'
}

#===============================================================================
cmd_watch() {
  local name="" timeout=600
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --timeout) timeout="$2"; shift 2 ;;
      *) name="$1"; shift ;;
    esac
  done
  [[ -n "$name" ]] || die "用法: ${SCRIPT_NAME} watch <node-name> [--timeout 600]"
  need_kubectl
  step "等待 ${name} Ready（最长 ${timeout}s）"
  local waited=0 st=""
  while [[ "$waited" -lt "$timeout" ]]; do
    st="$(kc get node "$name" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)"
    if [[ "$st" == "True" ]]; then
      kc get node "$name" -o wide | sed 's/^/  /'
      ok "${name} 已 Ready（用时 ${waited}s）"
      break
    fi
    if [[ -n "$st" ]]; then
      printf '  [%4ss] Ready=%s  未就绪原因: %s\n' "$waited" "$st" \
        "$(kc get node "$name" -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}' 2>/dev/null)"
    else
      printf '  [%4ss] 节点对象尚未出现（kubelet 还在引导）\n' "$waited"
    fi
    sleep 10; waited=$((waited+10))
  done
  if [[ "$st" != "True" ]]; then
    bad "超时未 Ready。排查建议："
    log "   * node 未出现      → 节点上 journalctl -u kubelet -n 50 / tail -f"
    log "   * NetworkPluginNotReady → 节点上 /etc/cni/net.d 与 cilium agent 日志"
    log "   * 有 Pending CSR   → kubectl get csr | grep Pending"
    return 1
  fi
  step "该节点上的 DaemonSet Pod"
  kc -n kube-system get pod -o wide --field-selector "spec.nodeName=${name}" 2>/dev/null | sed 's/^/  /'
}

#===============================================================================
cmd_verify() {
  local name="${1:-}"
  [[ -n "$name" ]] || die "用法: ${SCRIPT_NAME} verify <node-name>"
  need_kubectl
  step "节点对象"
  if ! kc get node "$name" >/dev/null 2>&1; then bad "集群里没有 node ${name}"; return 1; fi
  kc get node "$name" -o wide | sed 's/^/  /'
  ok "containerRuntime=$(node_runtime "$name")"

  step "条件与容量"
  kc get node "$name" -o json 2>/dev/null \
    | jq -r '.status.conditions[] | "  \(.type)=\(.status) \(.reason // "") \(.message // "")"' \
    | grep -Ei 'Ready|MemoryPressure|DiskPressure|PIDPressure|NetworkUnavailable' || true
  kc describe node "$name" 2>/dev/null | awk '/Allocatable/,/^$/' | head -8 | sed 's/^/  /'

  step "Pod 网段（Cilium IPAM cluster-pool；node.spec.podCIDR 为空属正常）"
  kc get ciliumnode "$name" -o jsonpath='{.spec.ipam.podCIDRs}{"\n"}' 2>/dev/null | sed 's/^/  podCIDRs: /' || warn "无 CiliumNode（cilium 未接管？）"

  step "该节点上的系统 Pod"
  kc -n kube-system get pod -o wide --field-selector "spec.nodeName=${name}" 2>/dev/null | sed 's/^/  /'

  step "关键 DaemonSet 覆盖"
  local ds
  for ds in cilium cilium-envoy kube-proxy nodelocaldns; do
    local d r
    d="$(kc -n kube-system get ds "$ds" -o jsonpath='{.status.desiredNumberScheduled}' 2>/dev/null)"
    r="$(kc -n kube-system get ds "$ds" -o jsonpath='{.status.numberReady}' 2>/dev/null)"
    if [[ -n "$d" && -n "$r" && "$d" == "$r" ]]; then ok "$ds ${r}/${d}"; else warn "$ds ${r:-?}/${d:-?}"; fi
  done

  step "kube-proxy（本节点，nftables 模式）"
  local kpod
  kpod="$(kc -n kube-system get pod -l k8s-app=kube-proxy --field-selector "spec.nodeName=${name}" -o name 2>/dev/null | head -1)"
  if [[ -n "$kpod" ]]; then
    kc -n kube-system logs "$kpod" --tail=15 2>/dev/null | sed 's/^/  /'
  else
    warn "本节点上没有 kube-proxy Pod（DaemonSet 未覆盖？）"
  fi

  step "最近事件"
  kc get events -A --field-selector "involvedObject.name=${name}" 2>/dev/null | tail -15 | sed 's/^/  /'

  step "结论"
  local ready
  ready="$(kc get node "$name" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)"
  if [[ "$ready" == "True" ]]; then
    ok "节点 ${name} 已就绪"
  else
    bad "节点 ${name} 未 Ready（看上面 NetworkUnavailable / kubelet 相关条件）"
    return 1
  fi
}

#===============================================================================
cmd_cleanup() {
  local name="" yes=0
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --yes|-y) yes=1; shift ;;
      *) name="$1"; shift ;;
    esac
  done
  [[ -n "$name" ]] || die "用法: ${SCRIPT_NAME} cleanup <node-name> [--yes]"
  need_kubectl
  step "摘除节点 ${name}"
  if kc get node "$name" >/dev/null 2>&1; then
    [[ "$yes" == "1" ]] || { read -r -p "确认删除 node ${name} ? [y/N] " a </dev/tty; [[ "${a,,}" == y* ]] || die "已取消"; }
    kc delete node "$name" && ok "已删除 node 对象"
  else
    warn "集群里没有 node ${name}"
  fi
  step "清理该节点的残留 CSR"
  local list
  list="$(kc get csr -o json 2>/dev/null | jq -r --arg n "$name" '.items[] | select(.spec.username|test($n)) | .metadata.name' 2>/dev/null || true)"
  if [[ -n "$list" ]]; then
    while read -r c; do [[ -n "$c" ]] && kc delete csr "$c" && ok "已删除 CSR $c"; done <<<"$list"
  else
    ok "无与 ${name} 相关的 CSR"
  fi
  step "提醒"
  log "  节点侧还需清理旧身份: /root/tools/mc01-node-join.sh purge（或 reset）"
}

#===============================================================================
main() {
  mkdir -p "$TOOLS_DIR" 2>/dev/null || true
  case "${1:-help}" in
    status)        shift; cmd_status "$@" ;;
    token)         shift; cmd_token "$@" ;;
    precheck)      shift; cmd_precheck "$@" ;;
    push-config)   shift; cmd_push_config "$@" ;;
    render-proxy)  shift; cmd_render_proxy "$@" ;;
    watch)         shift; cmd_watch "$@" ;;
    verify)        shift; cmd_verify "$@" ;;
    cleanup)       shift; cmd_cleanup "$@" ;;
    help|-h|--help) usage ;;
    *) usage; exit 2 ;;
  esac
}
main "$@"
