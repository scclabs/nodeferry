#!/usr/bin/env bash
#===============================================================================
# nodeferry-node-join.sh —— nodeferry 的节点侧脚本：kubeadm 集群的节点接入 / 摘除动作
#                           （纯 kubeadm join + 身份清理，不跑 ansible/kubespray）
#
#   运行位置：目标计算节点本机（root）
#   集群名、控制面地址、token 一律由调用方给出——脚本里没有任何具体集群的信息，
#   默认值只描述 kubespray 的部署形态（目录、证书位置），与本集群是谁无关。
#   控制面侧动作（签发 token、暂存运行时配置、渲染本机代理）由 nodeferry 经 API 完成；
#   本脚本只负责节点侧动作，也可手工执行（此时 token 用 kubeadm token create 取得）。
#
# 子命令：
#   check     只读体检：OS/内核/运行时/CNI/本地代理/kubelet 配置/旧身份残留/连通性，
#             并预测 kubeadm join 会命中哪些 preflight 报错
#   prepare   幂等补齐：sysctl、内核模块、hosts、目录、containerd 配置+certs.d、runc、
#             /opt/cni/bin、预拉 pause 与 nginx 镜像
#   purge     清理“别处集群的旧身份”（kubelet.conf / ca.crt / /var/lib/kubelet/pki），停 kubelet
#   join      执行 kubeadm join（JOIN_TOKEN 必填，JOIN_TOKEN_CACERT_HASH 强烈建议）
#   verify    join 后本机自检
#   reset     彻底重置本机 k8s 状态（保留 kubespray 侧 kubelet.env / kubelet-config.yaml）
#
# 典型流程（root）。MASTER 必填、无默认值：
#   MASTER=192.0.2.10 ./nodeferry-node-join.sh check
#   MASTER=192.0.2.10 ./nodeferry-node-join.sh prepare
#   ./nodeferry-node-join.sh purge
#   MASTER=192.0.2.10 JOIN_URL=192.0.2.10:6443 JOIN_TOKEN=xxx \
#   JOIN_TOKEN_CACERT_HASH=sha256:yyy ./nodeferry-node-join.sh join
#   MASTER=192.0.2.10 ./nodeferry-node-join.sh verify
#
# 关键背景（kubespray 部署形态；这里只有形态，没有具体集群的地址）：
#   * kubespray 的 kube_cert_dir = /etc/kubernetes/ssl，且 /etc/kubernetes/pki -> ssl 符号链接
#   * kubelet 用 kubespray 渲染的 /etc/kubernetes/kubelet-config.yaml
#       clientCAFile: /etc/kubernetes/ssl/ca.crt   -> 该文件必须存在，否则 kubelet 起不来
#       protectKernelDefaults: true / failSwapOn: true / failCgroupV1: true
#   * kube-proxy 是 DaemonSet（nftables 模式），Cilium 用 k8sServiceHost=localhost，
#     所以 worker 上必须有 nginx-proxy 静态 Pod 监听 127.0.0.1:6443
#===============================================================================
set -uo pipefail

readonly SCRIPT_VERSION="1.0.0"
TOOLS_DIR="$(cd "$(dirname "$(readlink -f "$0")")" && pwd)"
readonly SCRIPT_NAME="$(basename "$(readlink -f "$0")")"

#---------------- 可用环境变量覆盖的参数 ----------------
# 控制面地址**没有默认值**：给一个默认值等于把某一套具体集群写死在通用脚本里。
# 需要它的子命令（check / prepare）会显式要求，缺了就报错，而不是猜一个控制面出来。
MASTER="${MASTER:-}"                                   # 控制面（用于取 CA / 同步配置）
MASTER_WAS_SET=0; [[ -n "$MASTER" ]] && MASTER_WAS_SET=1  # verify 的交叉校验只在显式给出时才做
JOIN_URL="${JOIN_URL:-${MASTER:+${MASTER}:6443}}"        # 给了 MASTER 才推导，否则必须显式给
JOIN_TOKEN="${JOIN_TOKEN:-}"
JOIN_TOKEN_CACERT_HASH="${JOIN_TOKEN_CACERT_HASH:-}"
CRI_SOCKET="${CRI_SOCKET:-unix:///run/containerd/containerd.sock}"
CERT_DIR="${CERT_DIR:-/etc/kubernetes/ssl}"
KUBE_CONF_DIR="${KUBE_CONF_DIR:-/etc/kubernetes}"
MANIFEST_DIR="${MANIFEST_DIR:-/etc/kubernetes/manifests}"
CONTAINERD_DIR="${CONTAINERD_DIR:-/etc/containerd}"
NGINX_DIR="${NGINX_DIR:-/etc/nginx}"
CNI_BIN_DIR="${CNI_BIN_DIR:-/opt/cni/bin}"
CNI_CONF_DIR="${CNI_CONF_DIR:-/etc/cni/net.d}"
# kubelet 状态目录。做成可覆盖只是为了用例能用临时目录验证 cleanup_plugin_residue，
# 正常路径上它永远是 /var/lib/kubelet。
KUBELET_DIR="${KUBELET_DIR:-/var/lib/kubelet}"
STAGING_DIR="${STAGING_DIR:-${TOOLS_DIR}/staging}"
LOG_DIR="${LOG_DIR:-${TOOLS_DIR}/logs}"
# 这四条是“我们主动造成的、预期内的”报错（预铺 manifests / kubelet.conf / pki-ca.crt，
# 以及旧 kubelet 仍占着 10250）。错误名由路径拼出来、不是版本化 API：
# 改动这里会被 Go 侧 TestIgnorePreflightErrorsAreLocked 拦住，请先读那段注释再改。
IGNORE_PREFLIGHT="${IGNORE_PREFLIGHT:-DirAvailable--etc-kubernetes-manifests,FileAvailable--etc-kubernetes-kubelet.conf,FileAvailable--etc-kubernetes-pki-ca.crt,Port-10250}"
SERVER_OVERRIDE="${SERVER_OVERRIDE:-}"                 # join 后把 kubelet.conf 的 server 改写为该值（kubespray worker 约定：localhost:6443）
ASSUME_YES="${ASSUME_YES:-0}"
FORCE="${FORCE:-0}"
PULL_IMAGES="${PULL_IMAGES:-0}"                        # check/verify 里是否真的拉镜像
# 节点 -> 控制面的第二跳：用 accept-new（TOFU）而不是 no。
# no 等于放弃主机密钥校验（可被中间人冒充控制面）；accept-new 只在首次记录，
# 之后密钥不匹配会直接拒连，且 known_hosts 显式固定，便于审计与清理。
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=6 -o LogLevel=ERROR
          -o UserKnownHostsFile=/root/.ssh/known_hosts)

# 输出一律用纯文本。原因：脚本的 stdout 会被 nodeferry 逐行搬进日志
# （`<子命令>: <行>`），ANSI 颜色控制码在那里不是颜色，而是一串读不懂的乱码。
# 判定结果靠行首标记（[ OK ] / [WARN] / [FAIL]），不靠颜色。
PASS_N=0; WARN_N=0; FAIL_N=0

log()  { printf '%s\n' "$*"; }
info() { printf '[INFO] %s\n' "$*"; }
step() { printf '\n== %s ==\n' "$*"; }
ok()   { printf '  [ OK ] %s\n' "$*"; PASS_N=$((PASS_N+1)); }
warn() { printf '  [WARN] %s\n' "$*"; WARN_N=$((WARN_N+1)); }
bad()  { printf '  [FAIL] %s\n' "$*"; FAIL_N=$((FAIL_N+1)); }
die()  { printf '[ERROR] %s\n' "$*" >&2; exit 1; }

have()      { command -v "$1" >/dev/null 2>&1; }
ts()        { date +%Y%m%d-%H%M%S; }
crictl_()   { crictl --runtime-endpoint "$CRI_SOCKET" "$@"; }
need_root() { [[ "$(id -u)" -eq 0 ]] || die "请用 root 运行：sudo ${SCRIPT_NAME} $*"; }
# 需要控制面地址的子命令显式要求它，而不是靠一个内置默认值兜底（兜底会猜错集群）。
need_master() {
  [[ -n "$MASTER" ]] || die "缺少 MASTER：本子命令需要控制面地址，请显式传入（如 MASTER=192.0.2.10 sudo ${SCRIPT_NAME} $1）"
}

confirm() {
  [[ "$ASSUME_YES" == "1" ]] && return 0
  local ans=""
  read -r -p "$1 [y/N] " ans </dev/tty || true
  [[ "${ans,,}" == "y" || "${ans,,}" == "yes" ]]
}

ssh_master() { mkdir -p -m 700 /root/.ssh 2>/dev/null || true; ssh "${SSH_OPTS[@]}" "root@${MASTER}" "$@"; }
master_ready() { ssh_master true >/dev/null 2>&1; }

ca_fp() {  # $1 = ca.crt 路径 -> 公钥指纹（= kubeadm --discovery-token-ca-cert-hash 的值）
  [[ -r "$1" ]] || return 1
  openssl x509 -in "$1" -noout -pubkey 2>/dev/null \
    | openssl pkey -pubin -outform der 2>/dev/null \
    | sha256sum | cut -d' ' -f1
}
MASTER_FP_OUT=""   # master_ca_fp 的结果：控制面 CA 指纹（取不到时为空）
MASTER_FP_ERR=""   # 取不到时的原因（ssh stderr 的最后一行非空行），供 verify 说明为什么取不到

# master_ca_fp 取控制面 CA 指纹：结果同时写在 stdout 与 MASTER_FP_OUT。
#
# 为什么要有 MASTER_FP_OUT 这个“多余”的出口：MASTER_FP_ERR 只有在**直接调用**时才传得出来
# （`master_ca_fp >/dev/null; fp="$MASTER_FP_OUT"`）。写成 `$(master_ca_fp)` 就是子 shell，
# 里面设的两个变量都会丢——真机验证时就因此让失败原因一直是空的，而“为什么取不到”恰恰是
# 这个 WARN 的全部价值。需要原因的调用方必须直接调用，不要用命令替换。
master_ca_fp() {
  local errf
  errf="$(mktemp 2>/dev/null)" || errf=/dev/null
  MASTER_FP_OUT="$(ssh_master "openssl x509 -in ${CERT_DIR}/ca.crt -noout -pubkey | openssl pkey -pubin -outform der | sha256sum" 2>"$errf" | cut -d' ' -f1)"
  MASTER_FP_ERR=""
  if [[ "$errf" != /dev/null ]]; then
    # host key 冲突时 ssh 的 stderr 以 @@@@ 边框开头，首行没有信息量；取最后一行非空行
    # （那才是 "Host key verification failed." 这类真正说明问题的一句）。
    # 顺手去掉 \r：真机上 ssh 的 host key 警告带 CR，原样进日志就是乱码。
    MASTER_FP_ERR="$(grep -v '^[[:space:]]*$' "$errf" 2>/dev/null | tail -1 | tr -d '\r')"
    rm -f "$errf"
  fi
  printf '%s' "$MASTER_FP_OUT"
}

# 交叉校验（可选、冗余）：本机 CA 指纹是否也等于控制面上的 CA。
#
# 三态——"取不到控制面的 CA"与"CA 不一致"必须分开：第二跳 SSH 没打通（known_hosts 冲突 /
# 免密没建 / 22 被拦）时取不到值，此时报"不一致"会把一次成功的搬迁误判成失败，还会引出
# "掉头（撤销）"这种错误建议。硬判据（kubelet.conf 与节点 ca.crt 同源）并不依赖这一跳，
# 编排路径下工具还会独立核对节点 CA 与注册表 CA，所以取不到就只说明"本次跳过"。
crosscheck_master_ca() {   # $1 = 本机 CA 指纹（调用方保证非空）
  [[ "${MASTER_WAS_SET:-0}" == "1" ]] || return 0   # 没给 MASTER 就不猜控制面，免得误报
  local want="${1:-}" mfp
  master_ca_fp >/dev/null   # 直接调用：命令替换会丢掉 MASTER_FP_ERR（见 master_ca_fp 注释）
  mfp="$MASTER_FP_OUT"
  if [[ -z "$mfp" ]]; then
    warn "  取不到 MASTER=${MASTER} 的 CA 指纹（节点→控制面第二跳 SSH 未打通${MASTER_FP_ERR:+：${MASTER_FP_ERR}}）→ 跳过交叉校验"
  elif [[ "$want" == "$mfp" ]]; then
    ok "  且与 MASTER=${MASTER} 的集群 CA 一致"
  else
    bad "  与 MASTER=${MASTER} 的集群 CA 不一致（本机 ${want:0:12}… / 控制面 ${mfp:0:12}…）"
  fi
}
# master_ca_agreement 把"节点侧某份 CA 凭据"与 MASTER 那套集群的 CA 核对成三态。
#
# 与 crosscheck_master_ca 同一套语义：**取不到 ≠ 一致**。旧写法在第二跳 SSH 不通时照样打印
# "已存在的 ca.crt 与集群一致" / "CA hash 与控制面一致"——把"根本没核对"报成"核对通过"，
# 与本仓库"取不到值不算通过"的原则相反（而第二跳不通在真机上并不罕见）。
#
# 参数：$1 = 本机 CA 指纹；$2 = 被核对的东西（进日志）；$3 = 不一致时的处置建议。
master_ca_agreement() {
  local want="${1:-}" what="${2:-本机 CA}" remedy="${3:-先 purge}" mfp
  master_ca_fp >/dev/null   # 直接调用：命令替换会丢掉 MASTER_FP_ERR（见 master_ca_fp 注释）
  mfp="$MASTER_FP_OUT"
  if [[ -z "$mfp" ]]; then
    warn "  取不到 MASTER=${MASTER} 的 CA 指纹（节点→控制面第二跳 SSH 未打通${MASTER_FP_ERR:+：${MASTER_FP_ERR}}）→ 未核对${what}"
  elif [[ "$want" == "$mfp" ]]; then
    ok "  ${what}与 MASTER=${MASTER} 的集群 CA 一致"
  else
    die "${what}与 MASTER=${MASTER} 的集群 CA 不一致（本机 ${want:0:12}… / 控制面 ${mfp:0:12}…） → ${remedy}"
  fi
}

expected_fp() { printf '%s' "${JOIN_TOKEN_CACERT_HASH#sha256:}" | tr 'A-F' 'a-f'; }

kubeconfig_ca_fp() {   # 从 kubeconfig 推断它信任的 CA 指纹（内嵌 data 或外链文件）
  local f="$1" tmp
  [[ -r "$f" ]] || return 1
  tmp="$(mktemp)"
  if grep -q 'certificate-authority-data' "$f"; then
    awk '/certificate-authority-data/{print $2}' "$f" | base64 -d >"$tmp" 2>/dev/null || { rm -f "$tmp"; return 1; }
  else
    local p
    p="$(awk '/certificate-authority:/{print $2}' "$f")"
    [[ -r "$p" ]] || { rm -f "$tmp"; return 1; }
    cp "$p" "$tmp"
  fi
  ca_fp "$tmp"; rm -f "$tmp"
}
kubeconfig_client_cert() {   # 打印客户端证书的 subject / notAfter（兼容内嵌 data 与证书轮转后的文件路径）
  local f="$1" src="" tmp=""
  [[ -r "$f" ]] || return 1
  if grep -q 'client-certificate-data' "$f"; then
    tmp="$(mktemp)"; src="$tmp"
    awk '/client-certificate-data/{print $2}' "$f" | base64 -d >"$tmp" 2>/dev/null
  else
    src="$(awk '/client-certificate:/{print $2}' "$f" | head -1)"
    [[ -n "$src" && -r "$src" ]] || return 1
  fi
  openssl x509 -in "$src" -noout -subject -enddate 2>/dev/null
  [[ -n "$tmp" ]] && rm -f "$tmp"
  return 0
}

#===============================================================================
usage() {
cat <<EOF
${SCRIPT_NAME} v${SCRIPT_VERSION} —— 计算节点接入 / 摘除（纯 kubeadm join）

用法: sudo [ENV=...] ${SCRIPT_NAME} <check|prepare|purge|join|verify|reset|detach|hygiene|help>

子命令:
  check     只读体检，输出 OK/WARN/FAIL 清单，并预测 kubeadm 会命中的 preflight 报错
  prepare   幂等补齐节点前置（sysctl/模块/hosts/目录/containerd/certs.d/runc/CNI/镜像）
  purge     删除“别处集群的旧身份”并停 kubelet（不留副本）
  join      执行 kubeadm join（需 JOIN_TOKEN）
  verify    join 后本机自检（kubelet/证书/本地代理/容器）
  reset     彻底重置本机 k8s 状态（保留 kubespray 侧 kubelet.env / kubelet-config.yaml）
  detach    跨集群平移第一步：停 kubelet → 删除旧身份 → 清 CNI/BPF/nft 残留（组件全留、副本不留）
  hygiene   只做“清运行时残留”（停 kubelet + 清容器/沙箱/CNI/BPF/nft），供 nodeferry 的切换步骤复用

环境变量（默认值只描述部署形态，不含具体集群）:
  MASTER=${MASTER}                  （check/prepare 必填，无默认值）控制面地址：取 CA / 同步配置 / 推导 JOIN_URL
  JOIN_URL=${JOIN_URL}             apiserver 地址
  JOIN_TOKEN=                        kubeadm bootstrap token（由 nodeferry 签发；手工执行用 kubeadm token create）
  JOIN_TOKEN_CACERT_HASH=            sha256:...（kubeadm token create --print-join-command 会给出）
  CRI_SOCKET=${CRI_SOCKET}
  CERT_DIR=${CERT_DIR}       kubespray: kube_cert_dir（/etc/kubernetes/pki 是指向它的软链）
  IGNORE_PREFLIGHT=${IGNORE_PREFLIGHT}
  SERVER_OVERRIDE=localhost:6443     join 后把 kubelet.conf 的 server 改写成该值（跨集群平移时对齐目标集群约定）
  PULL_IMAGES=1                      check/verify 时真的执行 crictl pull
  ASSUME_YES=1                       跳过交互确认
  FORCE=1                            允许在已有 kubelet.conf 时强行 join（不推荐）

示例:
  sudo MASTER=192.0.2.10 ./${SCRIPT_NAME} check
  sudo MASTER=192.0.2.10 ./${SCRIPT_NAME} prepare
  sudo ./${SCRIPT_NAME} purge
  sudo MASTER=192.0.2.10 JOIN_URL=192.0.2.10:6443 JOIN_TOKEN=abc123.xyz \\
       JOIN_TOKEN_CACERT_HASH=sha256:... ./${SCRIPT_NAME} join
  sudo MASTER=192.0.2.10 ./${SCRIPT_NAME} verify
EOF
}

#===============================================================================
# 检查项实现
#===============================================================================
chk_os() {
  step "1. 主机与版本"
  local h; h="$(hostname)"
  log "  主机名: ${h}"
  if [[ "${h,,}" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]]; then ok "主机名是合法 DNS 子域（将作为 node 名）"; else bad "主机名不合法: $h"; fi
  if getent hosts "$h" >/dev/null 2>&1; then
    ok "主机名可解析: $(getent hosts "$h" | head -1)"
  else
    bad "主机名无法解析 → kubeadm preflight 会卡约 20s，且 node 注册异常；请在 /etc/hosts 加: 127.0.1.1 $h"
  fi
  log "  内核: $(uname -r)"
  if [[ "$(uname -r | cut -d. -f1)" -ge 5 ]]; then ok "内核 >= 5.13（nftables 模式 kube-proxy 需要）"; else bad "内核过旧，nftables 不可用"; fi
  local kv ka
  kv="$(kubelet --version 2>/dev/null | awk '{print $2}')"
  ka="$(kubeadm version -o short 2>/dev/null)"
  log "  kubelet=${kv:-未安装}  kubeadm=${ka:-未安装}"
  if [[ -n "$kv" && -n "$ka" && "${kv%%.*}" == "${ka%%.*}" ]]; then ok "kubelet/kubeadm 版本自洽"; else bad "kubelet/kubeadm 缺失或版本不一致"; fi
  if master_ready; then
    local mk
    mk="$(ssh_master 'kubeadm version -o short' 2>/dev/null)"
    log "  控制面 ${MASTER} kubeadm=${mk:-未知}"
    if [[ -n "$mk" && "$mk" == "$ka" ]]; then ok "与集群版本一致 ($ka)"; else bad "与集群版本不一致（集群 $mk / 本机 $ka）"; fi
  else
    warn "无法 SSH 到控制面 ${MASTER}（少部分检查会跳过；prepare 会退化为只做本地修复）"
  fi
  have nft && ok "nft 可用（$(nft --version)）" || bad "缺少 nft 命令（nftables 模式 kube-proxy 需要）"
}

chk_kernel() {
  step "2. 内核参数与模块"
  local m
  for m in overlay br_netfilter nf_conntrack; do
    if lsmod | awk '{print $1}' | grep -qx "$m" || modinfo "$m" >/dev/null 2>&1; then ok "模块 $m 可用"; else bad "模块 $m 不可用"; fi
  done
  if [[ "$(stat -fc %T /sys/fs/cgroup)" == "cgroup2fs" ]]; then ok "cgroup v2（kubelet failCgroupV1: true）"; else bad "不是 cgroup v2（/sys/fs/cgroup 类型=$(stat -fc %T /sys/fs/cgroup)）"; fi
  if [[ -z "$(swapon --show=NAME --noheadings 2>/dev/null)" ]]; then ok "swap 已关闭（kubelet failSwapOn: true）"; else bad "swap 仍开启: $(swapon --show=NAME --noheadings | tr '\n' ' ')"; fi
  local k v cur
  while read -r k v; do
    [[ -z "${k:-}" ]] && continue
    cur="$(sysctl -n "$k" 2>/dev/null || echo '?')"
    if [[ "$cur" == "$v" ]]; then ok "sysctl $k = $v"
    else bad "sysctl $k = $cur（期望 $v）← kubelet protectKernelDefaults:true 会硬校验，不修 kubelet 起不来"; fi
  done <<'EOF'
net.ipv4.ip_forward 1
net.bridge.bridge-nf-call-iptables 1
net.bridge.bridge-nf-call-arptables 1
net.bridge.bridge-nf-call-ip6tables 1
kernel.keys.root_maxbytes 25000000
kernel.keys.root_maxkeys 1000000
kernel.panic 10
kernel.panic_on_oops 1
vm.overcommit_memory 1
vm.panic_on_oom 0
EOF
}

chk_runtime() {
  step "3. 容器运行时 (containerd)"
  if systemctl is-active --quiet containerd; then ok "containerd.service active"; else bad "containerd.service 未运行"; fi
  systemctl is-enabled --quiet containerd 2>/dev/null && ok "containerd 开机自启" || warn "containerd 未设置开机自启"
  local cfg="${CONTAINERD_DIR}/config.toml"
  if [[ -r "$cfg" ]]; then
    local bin sandbox cfgpath
    bin="$(awk -F'"' '/BinaryName/{print $2}' "$cfg" | head -1)"
    cfgpath="$(awk -F'"' '/config_path/{print $2}' "$cfg" | head -1)"
    sandbox="$(awk -F'"' '/sandbox *=/{print $2}' "$cfg" | head -1)"
    log "  config: $cfg"
    [[ -n "$bin" && -x "$bin" ]] && ok "runc BinaryName 可执行: $bin" || bad "runc 路径不可用: ${bin:-未配置}（kubespray 为 /usr/local/bin/runc）"
    [[ "$cfgpath" == "${CONTAINERD_DIR}/certs.d" ]] && ok "certs.d 生效: $cfgpath" || warn "config_path = ${cfgpath:-未配置}（期望 ${CONTAINERD_DIR}/certs.d）"
    if grep -q 'SystemdCgroup *= *true' "$cfg"; then ok "SystemdCgroup = true（与 kubelet cgroupDriver: systemd 匹配）"; else bad "SystemdCgroup 不为 true → kubelet 会报 cgroup driver 不一致"; fi
    log "  sandbox(pause) = ${sandbox:-未设置}"
    if [[ -n "$sandbox" ]]; then
      if crictl_ images 2>/dev/null | grep -q "${sandbox##*/}"; then ok "pause 镜像本地已存在"; else
        if [[ "$PULL_IMAGES" == "1" ]]; then
          if crictl_ pull "$sandbox" >/dev/null 2>&1; then ok "pause 镜像拉取成功（镜像加速可用）"; else bad "pause 镜像拉取失败 → 检查 ${CONTAINERD_DIR}/certs.d 镜像加速与网络"; fi
        else warn "pause 镜像本地不存在（用 PULL_IMAGES=1 复检，或 join 后 kubelet 首次会拉）"; fi
      fi
    fi
  else
    bad "缺少 $cfg"
  fi
  if [[ -d "${CONTAINERD_DIR}/certs.d" ]]; then
    local n; n="$(find "${CONTAINERD_DIR}/certs.d" -maxdepth 1 -mindepth 1 -type d | wc -l)"
    [[ -f "${CONTAINERD_DIR}/certs.d/registry.k8s.io/hosts.toml" ]] && ok "certs.d 含 registry.k8s.io 镜像加速（共 $n 个前缀）" || bad "certs.d 缺少 registry.k8s.io 加速配置"
  else
    bad "缺少 ${CONTAINERD_DIR}/certs.d（无外网时必须从控制面/现有节点同步）"
  fi
}

chk_network() {
  step "4. CNI 与节点本地 API 代理"
  local miss=""
  for b in cilium-cni portmap host-local loopback bridge; do [[ -x "${CNI_BIN_DIR}/${b}" ]] || miss="${miss} ${b}"; done
  [[ -z "$miss" ]] && ok "${CNI_BIN_DIR} 参考插件齐全（含 cilium-cni/portmap）" || bad "${CNI_BIN_DIR} 缺少:${miss}"
  [[ -d "$CNI_CONF_DIR" ]] && ok "${CNI_CONF_DIR} 存在（conf 由 cilium-agent 自己下发，不要手写）" || bad "${CNI_CONF_DIR} 不存在"

  local mf="${MANIFEST_DIR}/nginx-proxy.yml"
  if [[ -r "$mf" ]]; then
    ok "nginx-proxy 静态 Pod 已预置: $mf"
    local img; img="$(awk '/image:/{print $2; exit}' "$mf")"
    log "  代理镜像: ${img:-未知}"
    if [[ -r "${NGINX_DIR}/nginx.conf" ]]; then
      if grep -qE "server ${MASTER}:6443" "${NGINX_DIR}/nginx.conf"; then ok "nginx.conf upstream 含控制面 ${MASTER}:6443"; else bad "nginx.conf upstream 不含 ${MASTER}（控制面清单变了？重跑一次 nodeferry move 会重渲染）"; fi
    else
      bad "缺少 ${NGINX_DIR}/nginx.conf（静态 Pod 挂载它，缺失会导致代理起不来）"
    fi
  else
    bad "缺少 ${mf} ← Cilium 用 k8sServiceHost=localhost，无本地代理该节点永远 NotReady"
  fi
  if ss -lntp 2>/dev/null | grep -q '127.0.0.1:6443'; then ok "127.0.0.1:6443 已在监听（本地代理工作）"; else warn "127.0.0.1:6443 未监听（kubelet 停止时正常；join 后应恢复）"; fi
  if curl -sk --max-time 5 "https://${JOIN_URL}/healthz" >/dev/null 2>&1; then ok "apiserver 可达: https://${JOIN_URL}/healthz"; else bad "apiserver 不可达: https://${JOIN_URL}"; fi
}

chk_kubelet() {
  step "5. kubelet 侧配置"
  if systemctl cat kubelet >/dev/null 2>&1; then
    ok "kubelet.service 存在"
    if systemctl cat kubelet | grep -q '/usr/local/bin/kubelet'; then ok "unit 用 /usr/local/bin/kubelet（kubespray 风格）"; else warn "unit 二进制路径非 kubespray 风格（deb 风格也可用）"; fi
    if systemctl cat kubelet | grep -q 'kubelet.env'; then ok "unit 读 /etc/kubernetes/kubelet.env"; else warn "unit 未读 kubelet.env（deb/kubeadm 风格，节点名与 node-ip 由别处决定）"; fi
  else
    bad "kubelet.service 不存在"
  fi
  local kc="${KUBE_CONF_DIR}/kubelet-config.yaml"
  if [[ -r "$kc" ]]; then
    ok "kubespray 渲染的 $kc 存在（kubelet 实际用它，而不是 /var/lib/kubelet/config.yaml）"
    local ca_file
    ca_file="$(awk '/clientCAFile/{print $2}' "$kc" | head -1)"
    log "  clientCAFile = ${ca_file:-未配置}"
    if [[ -n "$ca_file" && -r "$ca_file" ]]; then ok "clientCAFile 存在（join 后会写入集群 CA）"; else warn "clientCAFile 缺失: ${ca_file:-?}（join 会补；purge 后到 join 前缺失属正常）"; fi
    grep -q 'cgroupDriver: systemd' "$kc" && ok "cgroupDriver: systemd" || bad "cgroupDriver 不是 systemd"
    grep -q 'protectKernelDefaults: true' "$kc" && ok "protectKernelDefaults: true（对应第 2 节 sysctl 校验）" || warn "未开 protectKernelDefaults"
    grep -q 'serverTLSBootstrap: true' "$kc" && warn "serverTLSBootstrap: true → join 后需在控制面批准 kubelet-serving CSR" || ok "未开 serverTLSBootstrap（无需批准 serving CSR）"
    local cdns; cdns="$(awk '/^clusterDNS:/{getline; print $2}' "$kc")"
    log "  clusterDNS = ${cdns:-?}（nodelocaldns 应为 169.254.25.10）"
  else
    bad "缺少 $kc（kubelet.env 的 --config 指向它）"
  fi
  [[ -r "${KUBE_CONF_DIR}/kubelet.env" ]] && ok "kubelet.env 存在: $(awk -F'"' '/KUBELET_ADDRESS/{print $2}' "${KUBE_CONF_DIR}/kubelet.env") $(awk -F'"' '/KUBELET_HOSTNAME/{print $2}' "${KUBE_CONF_DIR}/kubelet.env")" || warn "无 kubelet.env"
  if systemctl is-active --quiet kubelet; then
    log "  kubelet: active (pid $(systemctl show -p MainPID --value kubelet))"
    warn "kubelet 正在运行 → kubeadm preflight 会报 Port-10250（purge 会停掉它）"
  else
    ok "kubelet 未运行"
  fi
}

chk_identity() {
  step "6. 旧集群身份残留（决定能不能直接 join）"
  local kc="${KUBE_CONF_DIR}/kubelet.conf" master_fp=""
  master_ready && master_fp="$(master_ca_fp)"
  [[ -n "$master_fp" ]] && log "  控制面 ${MASTER} CA 指纹 = ${master_fp}" || warn "拿不到控制面 CA 指纹"

  local any=0
  if [[ -e "$kc" ]]; then
    any=1
    bad "已存在 ${kc} → kubeadm preflight 报 FileAvailable--etc-kubernetes-kubelet.conf，必须先 purge"
    local fp cn
    fp="$(kubeconfig_ca_fp "$kc" || true)"
    log "  它信任的 CA 指纹 = ${fp:-未知}"
    if [[ -n "$fp" && -n "$master_fp" && "$fp" == "$master_fp" ]]; then
      warn "该身份属于本集群 → 若节点已 Ready 就无需再 join；确需重连可 purge 后重跑"
    elif [[ -n "$fp" ]]; then
      bad "该身份不属于本集群（CA 指纹不一致）→ 必须 purge 后重新 join"
    fi
    cn="$(kubeconfig_client_cert "$kc" || true)"
    [[ -n "$cn" ]] && log "  客户端证书: $(printf '%s' "$cn" | tr '\n' ' ')"
  else
    ok "无 ${kc}（join 前置就绪）"
  fi
  [[ -e "${KUBE_CONF_DIR}/bootstrap-kubelet.conf" ]] && { any=1; warn "存在 bootstrap-kubelet.conf（join 前应清掉）"; }
  [[ -e "${CERT_DIR}/ca.crt" ]] && {
    any=1
    local cfp; cfp="$(ca_fp "${CERT_DIR}/ca.crt")"
    if [[ -n "$master_fp" && "$cfp" == "$master_fp" ]]; then
      ok "${CERT_DIR}/ca.crt 与本集群一致"
    else
      bad "${CERT_DIR}/ca.crt 指纹 ${cfp} != 集群 ${master_fp}（别的集群的 CA，必须 purge）"
    fi
  }
  [[ -n "$(expected_fp)" ]] && log "  期望 CA 指纹（来自 JOIN_TOKEN_CACERT_HASH）= $(expected_fp)"

  local pat f found=0
  for pat in "${KUBE_CONF_DIR}"/kubelet.conf-* "${KUBE_CONF_DIR}"/kubelet.conf.*~ \
             "${KUBE_CONF_DIR}"/kubeadm-client.conf* "${CERT_DIR}"/ca.crt-* "${CERT_DIR}"/ca.crt.*~; do
    for f in $pat; do
      [[ -e "$f" ]] || continue
      found=1; any=1
      log "  残留: $f  ($(stat -c %y "$f" | cut -d. -f1))"
    done
  done
  [[ "$found" == "1" ]] && warn "存在 ansible / 其它流程留下的备份文件（kubelet.conf-*、ca.crt.*~ 等），purge 会一并归档" || ok "无备份类残留"

  if [[ -d /var/lib/kubelet/pki ]]; then
    local n; n="$(find /var/lib/kubelet/pki -type f 2>/dev/null | wc -l)"
    if [[ "$n" -gt 0 ]]; then
      any=1
      warn "/var/lib/kubelet/pki 有 $n 个旧证书文件（$(stat -c %y /var/lib/kubelet/pki | cut -d. -f1)）→ purge 会清空，避免 kubelet 复用旧客户端证书"
    else
      ok "/var/lib/kubelet/pki 为空"
    fi
  fi
  [[ "$any" == "0" ]] && ok "未发现旧身份残留，可直接 join"
}

predict_preflight() {
  step "7. kubeadm join 预检预测"
  if [[ -e "${KUBE_CONF_DIR}/kubelet.conf" ]]; then
    bad "FileAvailable--etc-kubernetes-kubelet.conf 会触发 → 先执行: ${SCRIPT_NAME} purge"
  else
    ok "FileAvailable--etc-kubernetes-kubelet.conf 不会触发"
  fi
  if [[ -e "${CERT_DIR}/ca.crt" ]]; then
    warn "FileAvailable--etc-kubernetes-pki-ca.crt 会触发（已默认忽略）"
  else
    ok "FileAvailable--etc-kubernetes-pki-ca.crt 不会触发"
  fi
  if [[ -e "${MANIFEST_DIR}/nginx-proxy.yml" ]]; then
    warn "DirAvailable--etc-kubernetes-manifests 会触发（nginx-proxy 预置，必需，已默认忽略）"
  fi
  if systemctl is-active --quiet kubelet; then
    warn "Port-10250 会触发（kubelet 在跑；脚本已默认忽略，purge 会停 kubelet）"
  fi
  log "  IGNORE_PREFLIGHT = ${IGNORE_PREFLIGHT}"
}

cmd_check() {
  need_root check
  need_master check
  log "节点接入体检  主机=$(hostname)  工具目录=${TOOLS_DIR}  $(date '+%F %T')"
  chk_os; chk_kernel; chk_runtime; chk_network; chk_kubelet; chk_identity; predict_preflight
  step "汇总"
  printf "  PASS=%d  WARN=%d  FAIL=%d\n" "$PASS_N" "$WARN_N" "$FAIL_N"
  if [[ "$FAIL_N" -gt 0 ]]; then
    log "  → 有 FAIL：先执行 ${SCRIPT_NAME} prepare（补齐环境）；身份类 FAIL 属预期，purge 后再 join"
    return 1
  fi
  log "  → 无 FAIL：可继续 ${SCRIPT_NAME} purge && ${SCRIPT_NAME} join"
  return 0
}

#===============================================================================
# prepare
#===============================================================================
write_sysctl() {
  local f=/etc/sysctl.d/99-kubernetes-cri.conf
  cat >"$f" <<'EOF'
# 节点接入用（与 kubespray preinstall 对齐）
net.ipv4.ip_forward = 1
net.bridge.bridge-nf-call-iptables = 1
net.bridge.bridge-nf-call-arptables = 1
net.bridge.bridge-nf-call-ip6tables = 1
# kubelet protectKernelDefaults: true 会硬校验以下 6 项
kernel.keys.root_maxbytes = 25000000
kernel.keys.root_maxkeys = 1000000
kernel.panic = 10
kernel.panic_on_oops = 1
vm.overcommit_memory = 1
vm.panic_on_oom = 0
fs.inotify.max_user_instances = 8192
EOF
  sysctl --system >/dev/null 2>&1 || true
  ok "sysctl 已写入 $f 并生效"
}

cmd_prepare() {
  need_root prepare
  need_master prepare
  step "A. 内核与参数"
  cat >/etc/modules-load.d/k8s.conf <<'EOF'
overlay
br_netfilter
nf_conntrack
nft_ct
dummy
EOF
  local m
  for m in overlay br_netfilter nf_conntrack nft_ct; do modprobe "$m" 2>/dev/null || true; done
  modprobe dummy numdummies=0 2>/dev/null || true
  ok "内核模块已加载并持久化 /etc/modules-load.d/k8s.conf"
  if [[ -n "$(swapon --show=NAME --noheadings 2>/dev/null)" ]]; then
    swapoff -a && ok "已关闭 swap"
    sed -ri '/\sswap\s/s/^#?/#/' /etc/fstab && ok "已注释 /etc/fstab 中的 swap"
  else
    ok "swap 本来就是关的"
  fi
  write_sysctl
  local h; h="$(hostname)"
  if ! getent hosts "$h" >/dev/null 2>&1; then
    printf '127.0.1.1 %s\n' "$h" >>/etc/hosts && ok "已补 /etc/hosts: 127.0.1.1 $h"
  else
    ok "主机名已可解析"
  fi
  timedatectl set-ntp true >/dev/null 2>&1 && ok "已开启 NTP 校时" || warn "开启 NTP 失败，请手工确认时间同步"

  step "B. 目录"
  mkdir -p "$CNI_BIN_DIR" "$CNI_CONF_DIR" /var/lib/cni "$MANIFEST_DIR" "$NGINX_DIR" "$CONTAINERD_DIR"
  ok "$CNI_BIN_DIR / $CNI_CONF_DIR / $MANIFEST_DIR / $NGINX_DIR 就绪"

  step "C. 从控制面/暂存目录同步运行时配置"
  local src="" tarball=""
  if [[ -d "${STAGING_DIR}/etc" || -d "${STAGING_DIR}/opt" ]]; then
    src="staging"
    info "使用暂存目录 ${STAGING_DIR}（由 nodeferry 在目标控制面暂存）"
  elif master_ready; then
    src="ssh"
    info "从控制面 ${MASTER} 拉取（本次直接 tar 流）"
  else
    warn "既无暂存目录也无法 SSH 控制面 → 跳过同步（保持现状）"
  fi
  if [[ -n "$src" ]]; then
    local tmpd; tmpd="$(mktemp -d)"
    if [[ "$src" == "staging" ]]; then
      cp -a "${STAGING_DIR}/." "$tmpd/" 2>/dev/null || true
    else
      ssh_master 'tar -C / -cf - etc/containerd/config.toml etc/containerd/certs.d opt/cni/bin usr/local/bin/runc 2>/dev/null' \
        | tar -C "$tmpd" -xf - 2>/dev/null || true
    fi
    # containerd 配置：备份后覆盖
    if [[ -f "${tmpd}/etc/containerd/config.toml" ]]; then
      if [[ -f "${CONTAINERD_DIR}/config.toml" ]] && ! cmp -s "${tmpd}/etc/containerd/config.toml" "${CONTAINERD_DIR}/config.toml"; then
        cp -a "${CONTAINERD_DIR}/config.toml" "${CONTAINERD_DIR}/config.toml.bak-$(ts)" && info "已备份原 containerd config.toml"
      fi
      install -m 0644 "${tmpd}/etc/containerd/config.toml" "${CONTAINERD_DIR}/config.toml" && ok "已同步 containerd config.toml（pause/镜像加速/SystemdCgroup）"
    fi
    if [[ -d "${tmpd}/etc/containerd/certs.d" ]]; then
      mkdir -p "${CONTAINERD_DIR}/certs.d"
      rsync -a "${tmpd}/etc/containerd/certs.d/" "${CONTAINERD_DIR}/certs.d/" && ok "已同步 certs.d（$(find "${CONTAINERD_DIR}/certs.d" -maxdepth 1 -mindepth 1 -type d | wc -l) 个前缀）"
    fi
    if [[ -d "${tmpd}/opt/cni/bin" ]]; then
      rsync -a "${tmpd}/opt/cni/bin/" "${CNI_BIN_DIR}/" && ok "已同步 $CNI_BIN_DIR"
    fi
    if [[ -f "${tmpd}/usr/local/bin/runc" && ! -x /usr/local/bin/runc ]]; then
      install -m 0755 "${tmpd}/usr/local/bin/runc" /usr/local/bin/runc && ok "已补 /usr/local/bin/runc"
    fi
    rm -rf "$tmpd"
  fi

  step "D. 重启 containerd 并校验"
  systemctl daemon-reload
  systemctl enable containerd >/dev/null 2>&1 || true
  systemctl restart containerd
  sleep 2
  if systemctl is-active --quiet containerd; then ok "containerd 已重启"; else bad "containerd 启动失败，见 journalctl -u containerd"; fi
  local sandbox=""
  sandbox="$(awk -F'"' '/sandbox *=/{print $2}' "${CONTAINERD_DIR}/config.toml" 2>/dev/null | head -1)"
  if [[ -n "$sandbox" ]]; then
    if crictl_ pull "$sandbox" >/dev/null 2>&1; then ok "pause 镜像可拉取: $sandbox"; else bad "pause 镜像拉取失败: $sandbox（检查 certs.d 与网络）"; fi
  else
    warn "containerd config 未设置 sandbox 镜像"
  fi
  local ngx=""
  [[ -r "${MANIFEST_DIR}/nginx-proxy.yml" ]] && ngx="$(awk '/image:/{print $2; exit}' "${MANIFEST_DIR}/nginx-proxy.yml")"
  if [[ -n "$ngx" ]]; then
    if crictl_ pull "$ngx" >/dev/null 2>&1; then ok "本地代理镜像可拉取: $ngx"; else warn "本地代理镜像拉取失败: $ngx"; fi
  fi
  step "prepare 完成"
  log "  下一步: JOIN_URL=... JOIN_TOKEN=... ./${SCRIPT_NAME} purge && ... join"
}

#===============================================================================
# purge / reset
#===============================================================================
purge_identity() {
  local removed=0 f
  for f in "${KUBE_CONF_DIR}/kubelet.conf" "${KUBE_CONF_DIR}/bootstrap-kubelet.conf" \
           "${CERT_DIR}/ca.crt" "${CERT_DIR}/ca.key"; do
    if [[ -e "$f" ]]; then rm -f "$f" && info "已删除 $f"; removed=1; fi
  done
  local pat
  for pat in "${KUBE_CONF_DIR}"/kubelet.conf-* "${KUBE_CONF_DIR}"/kubelet.conf.*~ \
             "${KUBE_CONF_DIR}"/kubeadm-client.conf* "${CERT_DIR}"/ca.crt-* "${CERT_DIR}"/ca.crt.*~; do
    for f in $pat; do
      [[ -e "$f" ]] || continue
      rm -f "$f" && info "已删除 $f"; removed=1
    done
  done
  if [[ -d /var/lib/kubelet/pki && -n "$(find /var/lib/kubelet/pki -type f 2>/dev/null)" ]]; then
    rm -f /var/lib/kubelet/pki/* 2>/dev/null || true
    info "已删除 /var/lib/kubelet/pki/*"
    removed=1
  fi
  for f in /var/lib/kubelet/config.yaml /var/lib/kubelet/kubeadm-flags.env /var/lib/kubelet/bootstrap-kubelet.conf; do
    [[ -e "$f" ]] && { rm -f "$f" && info "已删除 $f"; removed=1; }
  done
  [[ "$removed" == "1" ]] && ok "旧身份已删除（节点上不留副本；要回去就再 join 一次）" || ok "无旧身份需要清理"
}

cmd_purge() {
  need_root purge
  step "停止 kubelet（释放 10250，避免 preflight Port-10250）"
  systemctl stop kubelet 2>/dev/null && ok "kubelet 已停止" || warn "kubelet 未在运行"
  step "删除旧身份文件（不留副本）"
  [[ "$FORCE" == "1" ]] || confirm "将删除 ${KUBE_CONF_DIR}/kubelet.conf、${CERT_DIR}/ca.crt*、/var/lib/kubelet/pki/* 并保留 kubespray 的 kubelet.env/kubelet-config.yaml，继续？" \
    || die "已取消"
  purge_identity
  step "purge 完成（旧身份已删除）"
  log "  保留下来的 kubespray 侧文件: kubelet.env / kubelet-config.yaml / ${MANIFEST_DIR}/nginx-proxy.yml / ${NGINX_DIR}/nginx.conf"
  log "  ${CERT_DIR}/ca.crt 暂时缺失是正常的 —— 由 kubeadm join 从集群 CA 重新写入（/etc/kubernetes/pki 是指向它的软链）"
  log "  下一步: JOIN_URL=... JOIN_TOKEN=... JOIN_TOKEN_CACERT_HASH=... ./${SCRIPT_NAME} join"
}

cmd_reset() {
  need_root reset
  [[ "$FORCE" == "1" ]] || confirm "将彻底重置本机 k8s 状态（保留 containerd 配置与 kubespray 的 kubelet.env/kubelet-config.yaml），继续？" || die "已取消"
  local keep_manifest=""; keep_manifest="$(mktemp -d)"
  [[ -f "${MANIFEST_DIR}/nginx-proxy.yml" ]] && cp -a "${MANIFEST_DIR}/nginx-proxy.yml" "$keep_manifest/"
  systemctl stop kubelet 2>/dev/null || true
  if have kubeadm; then
    kubeadm reset -f --cri-socket "$CRI_SOCKET" >/dev/null 2>&1 && ok "kubeadm reset 完成" || warn "kubeadm reset 返回非 0（继续手工清理）"
  fi
  purge_identity
  rm -rf /var/lib/kubelet/* /var/lib/cni/* "${CNI_CONF_DIR}"/* /etc/kubernetes/*.conf
  mkdir -p "$MANIFEST_DIR"
  [[ -f "${keep_manifest}/nginx-proxy.yml" ]] && cp -a "${keep_manifest}/nginx-proxy.yml" "$MANIFEST_DIR/" && ok "已恢复 nginx-proxy.yml"
  rm -rf "$keep_manifest"
  ok "已清理 /var/lib/kubelet、/var/lib/cni、${CNI_CONF_DIR}、/etc/kubernetes/*.conf"
  log "  保留: ${KUBE_CONF_DIR}/kubelet.env、${KUBE_CONF_DIR}/kubelet-config.yaml、${MANIFEST_DIR}/nginx-proxy.yml、${NGINX_DIR}/nginx.conf、${CONTAINERD_DIR}/**"
  log "  下一步: ./${SCRIPT_NAME} check && ./${SCRIPT_NAME} join"
}

#===============================================================================
# join
#===============================================================================
# join_cmd_display 把 kubeadm join 的 argv 拼成**可以进日志**的样子：token 必须遮掉。
#
# 这一行会进工具日志、被日志采集收走、被贴进工单；而 bootstrap token 在 TTL 内是有效的
# 集群准入凭据。README 承诺过“token 不进命令行、不进日志”，所以任何回显都必须走这里。
# （kubeadm 自己写进 -v 日志的只有 token ID，那半截不构成凭据。）
join_cmd_display() {
  local shown="$*"
  [[ -n "$JOIN_TOKEN" ]] || { printf '%s' "$shown"; return 0; }
  printf '%s' "${shown/"$JOIN_TOKEN"/****}"
}

cmd_join() {
  need_root join
  [[ -n "$JOIN_URL" ]] || die "JOIN_URL 为空"
  [[ -n "$JOIN_TOKEN" ]] || die "缺少 JOIN_TOKEN —— 由 nodeferry 签发后传入（手工执行: kubeadm token create）"
  have kubeadm || die "缺少 kubeadm"

  step "join 前置检查"
  if [[ -e "${KUBE_CONF_DIR}/kubelet.conf" ]]; then
    if [[ "$FORCE" == "1" ]]; then
      warn "已存在 kubelet.conf，FORCE=1 继续"
    else
      die "已存在 ${KUBE_CONF_DIR}/kubelet.conf（本机已有 k8s 身份）→ 先执行: ${SCRIPT_NAME} purge"
    fi
  else
    ok "无残留 kubelet.conf"
  fi
  if [[ -e "${CERT_DIR}/ca.crt" ]]; then
    master_ca_agreement "$(ca_fp "${CERT_DIR}/ca.crt")" "已存在的 ca.crt" "先 purge"
  fi
  if [[ -n "$(expected_fp)" ]]; then
    master_ca_agreement "$(expected_fp)" "JOIN_TOKEN_CACERT_HASH" "重新签发 token（token 可能来自别的集群）"
  else
    warn "未提供 JOIN_TOKEN_CACERT_HASH（建议提供，避免中间人）"
  fi
  if ! systemctl is-active --quiet containerd; then die "containerd 未运行"; fi
  ok "containerd 运行中"
  if curl -sk --max-time 5 "https://${JOIN_URL}/healthz" >/dev/null 2>&1; then ok "apiserver 可达"; else die "apiserver 不可达: https://${JOIN_URL}"; fi
  if [[ -f "${CERT_DIR}/ca.crt" ]]; then warn "ca.crt 已存在 → preflight FileAvailable 已被忽略列表覆盖"; fi

  step "执行 kubeadm join"
  mkdir -p "$LOG_DIR"
  local logf="${LOG_DIR}/kubeadm-join-$(ts).log"
  local args=(join "$JOIN_URL" --token "$JOIN_TOKEN" --cri-socket "$CRI_SOCKET"
              --ignore-preflight-errors="$IGNORE_PREFLIGHT" --v=5)
  [[ -n "$JOIN_TOKEN_CACERT_HASH" ]] && args+=(--discovery-token-ca-cert-hash "$JOIN_TOKEN_CACERT_HASH")
  info "kubeadm $(join_cmd_display "${args[@]}")"
  info "日志: $logf"
  local rc=0
  kubeadm "${args[@]}" 2>&1 | tee "$logf" || rc=$?

  if [[ "$rc" -ne 0 ]]; then
    printf "\njoin 失败（退出码 %s）\n" "$rc"
    log "  常见错误速查："
    log "   * FileAvailable--... 已存在 → ./${SCRIPT_NAME} purge"
    log "   * token 过期/无效       → 重新签发 token（nodeferry 每次 join 前都会新签一个）"
    log "   * x509 / CA 校验失败     → CA hash 与集群不符"
    log "   * Node 注册后被踢        → 控制面 kubectl get csr / kubectl get node"
    log "  完整日志: $logf"
    return "$rc"
  fi
  ok "kubeadm join 成功"

  step "确保 kubelet 加载新 kubelet.conf"
  systemctl daemon-reload
  systemctl enable kubelet >/dev/null 2>&1 || true
  systemctl restart kubelet
  local i
  for i in $(seq 1 30); do
    [[ -s "${KUBE_CONF_DIR}/kubelet.conf" ]] && break
    sleep 2
  done
  if [[ -s "${KUBE_CONF_DIR}/kubelet.conf" ]]; then
    ok "kubelet.conf 已生成（TLS 引导完成）"
  else
    warn "kubelet.conf 尚未生成，等 1~3 分钟后再看，或查 journalctl -u kubelet -f"
  fi
  systemctl is-active --quiet kubelet && ok "kubelet active" || bad "kubelet 未运行"

  # 对齐目标集群的 API 入口约定（kubespray worker: kubelet.conf server = https://localhost:6443）
  if [[ -n "$SERVER_OVERRIDE" ]]; then
    step "改写 kubelet.conf 的 server 为 https://${SERVER_OVERRIDE}"
    cp -a "${KUBE_CONF_DIR}/kubelet.conf" "${KUBE_CONF_DIR}/kubelet.conf.bak-$(ts)"
    sed -i -E "s|^([[:space:]]*server:) https://[^[:space:]]+|\1 https://${SERVER_OVERRIDE}|" "${KUBE_CONF_DIR}/kubelet.conf"
    local srv; srv="$(awk '/server:/{print $2; exit}' "${KUBE_CONF_DIR}/kubelet.conf")"
    [[ "$srv" == "https://${SERVER_OVERRIDE}" ]] && ok "server = ${srv}" || bad "改写失败，当前 server = ${srv}"
    systemctl restart kubelet; sleep 6
    systemctl is-active --quiet kubelet && ok "kubelet 重启后 active" || bad "kubelet 重启失败"
  fi

  step "校验本地 API 代理后面到底是谁（防止串回上一个集群）"
  if curl -sk --max-time 8 https://127.0.0.1:6443/healthz 2>/dev/null | grep -q ok; then
    ok "127.0.0.1:6443/healthz = ok"
  else
    bad "127.0.0.1:6443/healthz 不通 → 代理未生效（查 ${MANIFEST_DIR}/nginx-proxy.yml 与 ${NGINX_DIR}/nginx.conf 的 upstream）"
  fi
  if [[ -r "${CERT_DIR}/ca.crt" ]]; then
    local vrc
    vrc="$(echo | timeout 8 openssl s_client -connect 127.0.0.1:6443 -CAfile "${CERT_DIR}/ca.crt" -verify_return_error 2>&1 | grep 'Verify return code' | tail -1)"
    if printf '%s' "$vrc" | grep -q 'code: 0 (ok)'; then
      ok "代理链路证书链校验通过（${vrc}）→ 127.0.0.1:6443 后面就是本集群"
    else
      bad "代理链路校验失败（${vrc:-无输出}）→ 127.0.0.1:6443 可能指向别的集群！立刻 systemctl stop kubelet 并检查 nginx.conf"
    fi
  fi

  step "join 收尾"
  log "  1) 本机自检:        ./${SCRIPT_NAME} verify"
  log "  2) 控制面确认就绪:  kubectl get node $(hostname) -w"
}

#===============================================================================
# verify
#===============================================================================
cmd_verify() {
  need_root verify
  local h; h="$(hostname)"
  log "join 后本机自检  $(date '+%F %T')"
  step "kubelet 与证书"
  systemctl is-active --quiet kubelet && ok "kubelet active" || bad "kubelet 未运行（journalctl -u kubelet -n 50）"
  ss -lntp 2>/dev/null | grep -q ':10250' && ok "10250 已监听" || bad "10250 未监听"
  if [[ -s "${KUBE_CONF_DIR}/kubelet.conf" ]]; then
    ok "kubelet.conf 存在"
    # 硬判据：kubelet.conf 信任的 CA 必须等于节点上 join 写入的 CA（集群无关，哪套集群都对）
    local cfp sfp
    cfp="$(kubeconfig_ca_fp "${KUBE_CONF_DIR}/kubelet.conf" || true)"; sfp="$(ca_fp "${CERT_DIR}/ca.crt" 2>/dev/null || true)"
    if [[ -n "$cfp" && -n "$sfp" && "$cfp" == "$sfp" ]]; then
      ok "kubelet.conf 信任的 CA = 节点 ${CERT_DIR}/ca.crt（同一集群）"
      crosscheck_master_ca "$cfp"   # 可选、冗余：取不到控制面 CA 只跳过，不判失败
    else
      bad "kubelet.conf 的 CA 指纹 ${cfp:-?} != 节点 ${CERT_DIR}/ca.crt ${sfp:-?}"
    fi
    local cert; cert="$(kubeconfig_client_cert "${KUBE_CONF_DIR}/kubelet.conf" || true)"
    log "  客户端证书: $(printf '%s' "$cert" | tr '\n' ' ')"
    if printf '%s' "$cert" | grep -q "CN *= *system:node:${h}"; then ok "客户端证书 CN = system:node:${h}"; else warn "客户端证书 CN 与主机名不一致（检查 --hostname-override）"; fi
  else
    bad "kubelet.conf 不存在 → TLS 引导未完成"
  fi
  [[ -r "${CERT_DIR}/ca.crt" ]] && ok "${CERT_DIR}/ca.crt 已写入" || bad "缺少 ${CERT_DIR}/ca.crt（kubelet clientCAFile 会失败）"
  cat "${KUBE_CONF_DIR}/kubelet.conf" 2>/dev/null | awk '/server:/{print "  server = "$2}'

  step "本地 API 代理与容器"
  if curl -sk --max-time 5 https://127.0.0.1:6443/healthz >/dev/null 2>&1; then ok "127.0.0.1:6443/healthz ok（nginx-proxy 静态 Pod 正常）"; else warn "127.0.0.1:6443 不通（kubelet 刚重启时代理会稍慢；持续不通则检查 manifests/nginx-proxy.yml 与 /etc/nginx/nginx.conf）"; fi
  local ps; ps="$(crictl_ ps 2>/dev/null | tail -n +2 || true)"
  if [[ -n "$ps" ]]; then
    ok "本机容器: $(printf '%s\n' "$ps" | grep -c .) 个"
    printf '%s\n' "$ps" | awk '{print "    "$0}'
  else
    warn "crictl ps 无容器（DaemonSet 还没调度过来，正常需要 1~3 分钟）"
  fi
  local nftn=0; have nft && nftn="$(nft list ruleset 2>/dev/null | wc -l)"
  [[ "$nftn" -gt 0 ]] && ok "nftables 规则已下发（$nftn 行，kube-proxy nftables 模式）" || warn "nft 规则为空（kube-proxy 还没落到本节点）"

  step "kubelet 近期报错"
  # 回看窗口从"kubelet 本次启动 + 宽限期"起：join 刚完成时，头几十秒的 CNI 未就绪
  # （NetworkPluginNotReady）与投影卷未同步（not registered）是必然噪声，固定回看 10 分钟
  # 会把它们全算成"近期错误"；真正持续的错误在宽限期之后照样会被抓到。
  local grace=45 since='-10 min' wintxt='近 10 分钟' up ks ts="" now
  now="$(date +%s)"
  up="$(cut -d' ' -f1 /proc/uptime 2>/dev/null || true)"
  ks="$(systemctl show -p ActiveEnterTimestampMonotonic --value kubelet 2>/dev/null || true)"
  if [[ -n "$up" && "$ks" =~ ^[0-9]+$ && "$ks" -gt 0 ]]; then
    ts="$(awk -v n="$now" -v u="$up" -v k="$ks" -v g="$grace" 'BEGIN{printf "%d", n-u+(k/1000000)+g}')"
    since="@${ts}"; wintxt="kubelet 本次启动 ${grace}s 之后"
  fi
  if [[ -n "$ts" && "$ts" -gt "$now" ]]; then
    log "  kubelet 启动不足 ${grace}s，本轮跳过报错检查（此时 CNI 未就绪、投影卷未同步是必然噪声）"
    log "  这一项要现在就看：等 ${grace}s 后重跑一次就会补上（节点侧 ${SCRIPT_NAME} verify，或 nodeferry 再跑同一条命令）"
  else
    local errs=""
    errs="$(journalctl -u kubelet --since "$since" --no-pager 2>/dev/null \
      | grep -iE 'error|failed' \
      | grep -viE 'Unable to register mirror pod|Failed to contact API server when waiting for CSINode|probeType="Startup"|probeResult="failure"|Failed to trigger a manual run|Failed to process watch event|task [0-9a-f]+ not found' \
      | tail -10 || true)"
    if [[ -z "$errs" ]]; then ok "${wintxt}无明显错误"
    else warn "近期错误（${wintxt}，已过滤正常噪声）:"; printf '%s\n' "$errs" | sed 's/^/    /'; fi
  fi

  step "汇总"
  printf "  PASS=%d  WARN=%d  FAIL=%d\n" "$PASS_N" "$WARN_N" "$FAIL_N"
  log "  控制面确认: kubectl get node ${h} -o wide"
  [[ "$FAIL_N" -eq 0 ]]
}

#===============================================================================
# 跨集群平移：detach（摘除 = 删除旧身份，节点上不留任何副本）
#===============================================================================
runtime_hygiene() {   # 清掉“上一个集群”在宿主机上的运行时残留（组件与镜像全部保留）
  step "清理上一个集群的运行时残留"
  if systemctl is-active --quiet kubelet; then
    systemctl stop kubelet && ok "kubelet 已停止"
  else
    ok "kubelet 本来就已停止"
  fi
  local ids
  ids="$(crictl_ ps -aq 2>/dev/null || true)"
  if [[ -n "$ids" ]]; then
    printf '%s\n' "$ids" | xargs -r crictl --runtime-endpoint "${CRI_SOCKET}" rm -f >/dev/null 2>&1
    ok "已清理旧容器 $(printf '%s\n' "$ids" | wc -l) 个（镜像保留）"
  fi
  ids="$(crictl_ pods -q 2>/dev/null || true)"
  if [[ -n "$ids" ]]; then
    printf '%s\n' "$ids" | xargs -r crictl --runtime-endpoint "${CRI_SOCKET}" rmp -f >/dev/null 2>&1
    ok "已清理旧 Pod 沙箱 $(printf '%s\n' "$ids" | wc -l) 个"
  fi
  rm -rf "${CNI_CONF_DIR:?}"/* 2>/dev/null || true
  rm -rf /var/lib/cni/* 2>/dev/null || true
  ok "已清空 ${CNI_CONF_DIR} 与 /var/lib/cni（新集群的 CNI agent 会重写）"
  rm -rf /var/run/cilium 2>/dev/null || true
  rm -rf /sys/fs/bpf/tc/globals/* 2>/dev/null || true
  rm -rf /sys/fs/bpf/cilium/* 2>/dev/null || true
  ok "已清理 /var/run/cilium 与 /sys/fs/bpf 下 cilium 固定对象"
  local l
  for l in $(ip -o link show 2>/dev/null | awk -F': ' '{print $2}' | cut -d@ -f1 | grep -E '^(cilium_host|cilium_net|cilium_vxlan|lxc)' || true); do
    ip link del "$l" 2>/dev/null && info "已删除网卡 $l"
  done
  local fam tab
  if have nft; then
    while read -r fam tab; do
      [[ -z "${tab:-}" ]] && continue
      nft delete table "$fam" "$tab" 2>/dev/null && info "已删除 nft 表 ${fam} ${tab}"
    done < <(nft list tables 2>/dev/null | awk '{print $2, $3}' | grep -E 'kube-proxy|cilium' || true)
  fi
  cleanup_plugin_residue
  ok "运行时残留清理完成（kubelet/containerd/runc/CNI 二进制、镜像、systemd 单元均保留）"
}

# cleanup_plugin_residue 清掉“上一个集群”在宿主机上留下的 kubelet 插件注册残留。
#
# 为什么必须清：kubelet 的 plugin watcher 会去 dial plugins_registry 下的**每个** socket。
# 驱动随旧容器一起被清掉之后，那个 socket 就成了没人监听的死文件，kubelet 于是连接失败、
# 按 1m/2m 退避一直重试——真机上 maas 留下的 nfs.csi.k8s.io-reg.sock 就这样刷了几个小时，
# 把“kubelet 近期报错”这一项验收一直顶成 WARN，直到下一次搬迁才好。
#
# 只删死 socket 与“非 kubelet 自己”的驱动目录：新集群的驱动起来时会自建 socket 与目录，
# 而 plugins/kubernetes.io 是 kubelet 自己的（含 CSI 卷挂载记账），一律保留。
cleanup_plugin_residue() {   # 幂等；KUBELET_DIR 可覆盖（用例用临时目录验证）
  local pr="${KUBELET_DIR}/plugins_registry" pd="${KUBELET_DIR}/plugins" n=0 d
  if [[ -d "$pr" ]]; then
    for d in "$pr"/*.sock; do
      [[ -S "$d" ]] || continue
      rm -f "$d" && n=$((n + 1))
    done
  fi
  if [[ -d "$pd" ]]; then
    for d in "$pd"/*; do
      [[ -d "$d" ]] || continue
      [[ "$(basename "$d")" == "kubernetes.io" ]] && continue
      rm -rf "$d" && info "已删除旧驱动目录 $d"
    done
  fi
  ok "已清理插件注册残留（${pr} 下 ${n} 个死 socket；${pd} 下非 kubernetes.io 的驱动目录）"
}

cmd_detach() {
  need_root detach
  log "从当前集群摘除节点（保留 kubelet/containerd 等组件）  $(date '+%F %T')"
  step "1. 停 kubelet + 清理当前集群运行时残留"
  runtime_hygiene
  step "2. 删除当前集群的身份文件（不留任何副本）"
  local removed=0 f
  for f in "${KUBE_CONF_DIR}/kubelet.conf" "${KUBE_CONF_DIR}/kubelet.conf".*~ \
           "${KUBE_CONF_DIR}/bootstrap-kubelet.conf" "${KUBE_CONF_DIR}/kubeadm-client.conf"* \
           "${CERT_DIR}/ca.crt" "${CERT_DIR}/ca.crt".*~; do
    [[ -e "$f" ]] || continue
    rm -f "$f" && info "已删除 $f"; removed=1
  done
  if [[ -d /var/lib/kubelet/pki && -n "$(find /var/lib/kubelet/pki -type f 2>/dev/null)" ]]; then
    rm -rf /var/lib/kubelet/pki/* 2>/dev/null || true
    info "已删除 /var/lib/kubelet/pki/*"
    removed=1
  fi
  rm -f /var/lib/kubelet/config.yaml /var/lib/kubelet/kubeadm-flags.env 2>/dev/null || true
  [[ "$removed" == "1" ]] && ok "旧身份文件已删除" || warn "没有可删除的身份文件"
  step "3. 保留清单（未做任何卸载）"
  for p in /usr/local/bin/kubelet /usr/local/bin/kubeadm /usr/local/bin/runc /usr/local/bin/crictl \
           /etc/systemd/system/kubelet.service "${KUBE_CONF_DIR}/kubelet.env" \
           "${KUBE_CONF_DIR}/kubelet-config.yaml" "${CNI_BIN_DIR}" "${CONTAINERD_DIR}/config.toml"; do
    [[ -e "$p" ]] && ok "保留 $p"
  done
  step "detach 完成（kubelet 处于停止状态，未卸载任何组件）"
  log "  节点上不留旧集群身份与证书（要回到哪一边，就再 move 一次过去）"
  log "  下一步: 目标侧准备与代理指向由 nodeferry 完成，然后 join（手工执行则自行准备 token 与代理配置）"
}

#===============================================================================
main() {
  mkdir -p "$TOOLS_DIR" "$LOG_DIR" 2>/dev/null || true
  case "${1:-help}" in
    check)    cmd_check ;;
    prepare)  cmd_prepare ;;
    purge)    cmd_purge ;;
    join)     cmd_join ;;
    verify)   cmd_verify ;;
    reset)    cmd_reset ;;
    detach)   cmd_detach ;;
    hygiene)  runtime_hygiene ;;
    help|-h|--help) usage ;;
    *) usage; exit 2 ;;
  esac
}
main "$@"
