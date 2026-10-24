#!/usr/bin/env bash
# mc01-node-switch.sh —— 双身份预置切换（同一批 GPU 计算节点在 maas / mlops 两套集群间平移）
#
# 核心思路
#   两套集群的“节点身份”各自**自包含**地离线存放在 /etc/kubernetes-identities/<tag>/：
#     kubelet.conf（已指向本目录的客户端证书）、kubelet-client.pem（证书+私钥）、ca.crt、
#     nginx.conf + nginx-proxy.yml（本地 API 代理，upstream 指向该集群控制面）、certs.d、identity.env
#   切换 = 校验身份 → 清运行时残留 → 落盘目标身份 → 启 kubelet。
#   **不重装、不重新 join（除非证书到期）、不重启 containerd、不动节点级配置。**
#
#   与 mc01-node-join.sh 的分工：join 负责“加入一个新集群/重建身份”；本脚本负责
#   “在已建立的两套身份之间来回切”，省掉 TLS 引导与配置下发。
#
# 子命令
#   list                                    列出两套身份 + 当前生效者
#   stage <tag> --live                      以“当前生效身份”为源固化一套身份
#   stage <tag> --snapshot <dir|tar.gz>     从 rollback 快照 / detach 归档固化一套身份
#   show <tag>                              打印某套身份详情
#   switch <tag> [--dry-run] [--force]      切到 <tag>
#   verify                                  校验当前生效身份 + 代理链路
#
# 环境变量
#   IDENTITY_ROOT=/etc/kubernetes-identities   身份库根目录
#   MIN_CERT_DAYS=30                           客户端证书剩余有效期下限，低于则拒绝切换
#   REJOIN_URL / REJOIN_TOKEN / REJOIN_CA_HASH 证书过期时的兜底：自动走一次 kubeadm join 重新发证
#   WAIT_TIMEOUT=180                           切换后等待就绪的秒数
set -uo pipefail

SCRIPT_NAME="$(basename "$0")"
SCRIPT_VERSION="1.0.0"

TOOLS_DIR="${TOOLS_DIR:-/root/tools}"
LOG_DIR="${LOG_DIR:-$TOOLS_DIR/logs}"
BACKUP_ROOT="${BACKUP_ROOT:-$TOOLS_DIR/backup}"
IDENTITY_ROOT="${IDENTITY_ROOT:-/etc/kubernetes-identities}"
JOIN_SCRIPT="${JOIN_SCRIPT:-$TOOLS_DIR/mc01-node-join.sh}"

KUBELET_CONF="${KUBELET_CONF:-/etc/kubernetes/kubelet.conf}"
CERT_DIR="${CERT_DIR:-/etc/kubernetes/ssl}"
CA_FILE="$CERT_DIR/ca.crt"
NGINX_CONF="${NGINX_CONF:-/etc/nginx/nginx.conf}"
MANIFEST_DIR="${MANIFEST_DIR:-/etc/kubernetes/manifests}"
NGINX_MANIFEST="$MANIFEST_DIR/nginx-proxy.yml"
KUBELET_CONFIG="${KUBELET_CONFIG:-/etc/kubernetes/kubelet-config.yaml}"
KUBELET_ENV="${KUBELET_ENV:-/etc/kubernetes/kubelet.env}"
CONTAINERD_CERTS_D="${CONTAINERD_CERTS_D:-/etc/containerd/certs.d}"
CRI_SOCKET="${CRI_SOCKET:-unix:///run/containerd/containerd.sock}"
KUBELET_PKI_DIR="${KUBELET_PKI_DIR:-/var/lib/kubelet/pki}"
KUBELET_CLIENT_PEM="$KUBELET_PKI_DIR/kubelet-client-current.pem"

MIN_CERT_DAYS="${MIN_CERT_DAYS:-30}"
WAIT_TIMEOUT="${WAIT_TIMEOUT:-180}"
PROXY_TEST_URL="${PROXY_TEST_URL:-https://127.0.0.1:6443/healthz}"
PROXY_SERVER="${PROXY_SERVER:-https://localhost:6443}"

REJOIN_URL="${REJOIN_URL:-}"
REJOIN_TOKEN="${REJOIN_TOKEN:-}"
REJOIN_CA_HASH="${REJOIN_CA_HASH:-}"
REJOIN_SERVER_OVERRIDE="${REJOIN_SERVER_OVERRIDE:-localhost:6443}"

DRY_RUN=0
FORCE=0

BOLD=$'\033[1m'; NC=$'\033[0m'; RED=$'\033[31m'; GRN=$'\033[32m'; YEL=$'\033[33m'; CYN=$'\033[36m'

step() { printf '\n%s== %s ==%s\n' "$BOLD" "$*" "$NC"; }
ok()   { printf '  %s[ OK ]%s %s\n' "$GRN" "$NC" "$*"; }
info() { printf '%s[INFO]%s %s\n' "$CYN" "$NC" "$*"; }
warn() { printf '  %s[WARN]%s %s\n' "$YEL" "$NC" "$*" >&2; }
err()  { printf '  %s[FAIL]%s %s\n' "$RED" "$NC" "$*" >&2; }
die()  { err "$*"; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }

need_root() { [[ "$(id -u)" -eq 0 ]] || die "需要 root 运行"; }

usage() {
cat <<EOF
${BOLD}${SCRIPT_NAME} v${SCRIPT_VERSION}${NC} —— 双身份预置切换（节点在两套集群间平移）

用法: sudo [ENV=...] ${SCRIPT_NAME} <list|stage|show|switch|verify|help>

子命令:
  list                              列出身份库中的两套身份，并标出当前生效者
  stage <tag> --live                以“当前生效身份”为源，固化一套身份到 ${IDENTITY_ROOT}/<tag>
  stage <tag> --snapshot <路径>     从 rollback 快照目录/ tar.gz（或 detach 归档）固化一套身份
                                    可附加 --nginx <文件> --manifest <文件> 补齐代理配置
  show <tag>                        打印该身份的 server / CA 指纹 / 证书有效期 / 摘要
  switch <tag> [--dry-run] [--force]  切换到 <tag>（--dry-run 只校验并打印步骤，不落地）
  verify                            校验当前生效身份、本地代理链路、容器

切换做什么（预计 40–60s）:
  1 校验目标身份（文件齐全 + CA 指纹自洽 + 客户端证书 CN 正确 + 剩余有效期 ≥ ${MIN_CERT_DAYS} 天）
  2 备份当前身份到 ${BACKUP_ROOT}/switch-<from>-<ts>/
  3 清运行时残留（调用 ${SCRIPT_NAME%/*}/mc01-node-join.sh hygiene：停 kubelet / 清容器沙箱 / CNI / BPF / 网卡 / nft）
  4 落盘目标身份（kubelet.conf + ssl/ca.crt + nginx.conf + nginx-proxy.yml），并且**同步 --cert-dir 下的 kubelet-client-current.pem**
  5 启 kubelet，校验：本地代理 healthz + 证书链证明代理后面是本集群 + **用 kubelet 实际加载的证书请求目标集群 API 直到 200（注册成功）**

环境变量:
  IDENTITY_ROOT=${IDENTITY_ROOT}
  MIN_CERT_DAYS=${MIN_CERT_DAYS}                客户端证书剩余有效期下限（不足则拒绝，除非提供 REJOIN_*）
  JOIN_SCRIPT=${JOIN_SCRIPT}
  WAIT_TIMEOUT=${WAIT_TIMEOUT}
  REJOIN_URL / REJOIN_TOKEN / REJOIN_CA_HASH    证书过期兜底：自动 kubeadm join 重新发证
  PROXY_SERVER=${PROXY_SERVER}   两套身份的 kubelet.conf 统一使用该 server（默认经本地 nginx-proxy）
EOF
}

# ---------- 基础工具 ----------
idir()      { printf '%s/%s' "$IDENTITY_ROOT" "$1"; }
ienv()      { printf '%s/identity.env' "$(idir "$1")"; }
ca_fp()     { openssl x509 -in "$1" -noout -pubkey 2>/dev/null | openssl pkey -pubin -outform der 2>/dev/null | sha256sum | awk '{print $1}'; }
cert_end()  { openssl x509 -in "$1" -noout -enddate 2>/dev/null | cut -d= -f2; }
cert_cn()   { openssl x509 -in "$1" -noout -subject 2>/dev/null | sed -n 's/.*CN *= *//p'; }
cert_days_left() { # $1=pem
  local e; e="$(cert_end "$1")"; [[ -z "$e" ]] && { echo -1; return; }
  local end now; end="$(date -d "$e" +%s 2>/dev/null || echo 0)"; now="$(date +%s)"
  [[ "$end" -le 0 ]] && { echo -1; return; }
  echo $(( (end - now) / 86400 ))
}
env_get() { # $1=tag $2=key
  [[ -f "$(ienv "$1")" ]] || return 1
  sed -n "s/^$2=//p" "$(ienv "$1")" | head -1
}
crictl_() { crictl --runtime-endpoint "$CRI_SOCKET" "$@"; }
identity_tags() { [[ -d "$IDENTITY_ROOT" ]] && find "$IDENTITY_ROOT" -mindepth 1 -maxdepth 1 -type d -printf '%f\n' 2>/dev/null | sort; }

# 当前节点生效的是哪套身份：以 CA 指纹为权威判据
current_tag() {
  [[ -f "$CA_FILE" ]] || { echo ""; return; }
  local live_fp t fp
  live_fp="$(ca_fp "$CA_FILE")"
  while read -r t; do
    [[ -z "$t" ]] && continue
    fp="$(env_get "$t" CA_FP || true)"
    [[ -n "$fp" && "$fp" == "$live_fp" ]] && { echo "$t"; return; }
  done < <(identity_tags)
  echo "unknown"
}

# 从任意 kubelet.conf 里取 server / 客户端证书路径
conf_server()   { sed -n 's/^ *server: *//p' "$1" | head -1; }
conf_ccert()    { sed -n 's/^ *client-certificate: *//p' "$1" | head -1; }
conf_ckey()     { sed -n 's/^ *client-key: *//p' "$1" | head -1; }

# 把 kubelet.conf 里的客户端证书路径改写为身份库内的自包含文件（两套身份因此互不覆盖）
rewrite_conf() { # $1=src $2=dst $3=clientpem
  sed -e "s|^\( *client-certificate: *\).*|\1$3|" \
      -e "s|^\( *client-key: *\).*|\1$3|" "$1" >"$2"
}

# 两套身份的 kubelet.conf 统一走本地 nginx-proxy（与 kubespray worker 约定一致，两套身份结构因此完全对称）
normalize_server() { # $1=kubeletconf
  local srv="${PROXY_SERVER:-https://localhost:6443}"
  sed -i "s|^\( *server: *\).*|\1$srv|" "$1"
}

write_env() { # $1=dir $2=tag ; 其余字段从 $1 下已落盘的文件推导
  local dir="$1" tag="$2" server cps notafter ma
  server="$(conf_server "$dir/kubelet.conf")"
  cps="$(grep -oE 'server [0-9.]+:6443' "$dir/nginx.conf" 2>/dev/null | awk '{print $2}' | cut -d: -f1 | paste -sd' ' -)"
  notafter="$(cert_end "$dir/kubelet-client.pem")"
  ma="$(printf '%s' "$cps" | awk '{print $1}')"
  cat >"$dir/identity.env" <<EOF
TAG=$tag
SERVER=$server
MASTER=$ma
CP_IPS=$cps
CA_FP=$(ca_fp "$dir/ca.crt")
CLIENT_CN=$(cert_cn "$dir/kubelet-client.pem")
CLIENT_NOTAFTER=$notafter
STAGED_AT=$(date '+%Y-%m-%d %H:%M:%S')
KUBELET_CONF_SHA256=$(sha256sum "$dir/kubelet.conf" | awk '{print $1}')
NGINX_CONF_SHA256=$(sha256sum "$dir/nginx.conf" 2>/dev/null | awk '{print $1}')
KUBELET_CONFIG_SHA256=$(sha256sum "$dir/kubelet-config.yaml" 2>/dev/null | awk '{print $1}')
CERT_DAYS_LEFT=$(cert_days_left "$dir/kubelet-client.pem")
EOF
  chmod 700 "$dir"; chmod 600 "$dir"/*.pem "$dir/ca.crt" "$dir/kubelet.conf" "$dir/identity.env" 2>/dev/null || true
}

# ---------- stage ----------
collect_live() { # $1=dir
  local dir="$1"
  [[ -f "$KUBELET_CONF" ]] || die "当前没有 $KUBELET_CONF，无法以 live 为源固化身份"
  install -m 600 "$KUBELET_CONF" "$dir/kubelet.conf.orig"
  install -m 600 "$CA_FILE" "$dir/ca.crt"
  [[ -f "$NGINX_CONF" ]] && install -m 644 "$NGINX_CONF" "$dir/nginx.conf"
  [[ -f "$NGINX_MANIFEST" ]] && install -m 644 "$NGINX_MANIFEST" "$dir/nginx-proxy.yml"
  [[ -f "$KUBELET_CONFIG" ]] && install -m 600 "$KUBELET_CONFIG" "$dir/kubelet-config.yaml"
  [[ -f "$KUBELET_ENV" ]] && install -m 600 "$KUBELET_ENV" "$dir/kubelet.env"
  local cpem ckey
  cpem="$(conf_ccert "$dir/kubelet.conf.orig")"; ckey="$(conf_ckey "$dir/kubelet.conf.orig")"
  [[ -n "$cpem" && "$cpem" != "<none>" ]] || die "kubelet.conf 里找不到 client-certificate"
  local real; real="$(readlink -f "$cpem")"
  [[ -f "$real" ]] || die "客户端证书不存在: $cpem"
  cat "$real" >"$dir/kubelet-client.pem"
  if [[ -n "$ckey" && "$ckey" != "<none>" && "$(readlink -f "$ckey")" != "$real" ]]; then
    cat "$(readlink -f "$ckey")" >>"$dir/kubelet-client.pem"
  fi
  rewrite_conf "$dir/kubelet.conf.orig" "$dir/kubelet.conf" "$dir/kubelet-client.pem"
  normalize_server "$dir/kubelet.conf"
  rm -f "$dir/kubelet.conf.orig"
  if [[ -d "$CONTAINERD_CERTS_D" ]]; then rm -rf "$dir/certs.d"; cp -a "$CONTAINERD_CERTS_D" "$dir/certs.d" 2>/dev/null || true; fi
}

collect_snapshot() { # $1=dir $2=snapshot路径 $3=nginx覆盖 $4=manifest覆盖
  local dir="$1" src="$2" ngx="${3:-}" mf="${4:-}" tar=""
  if [[ -d "$src" && -f "$src/cluster-files.tar.gz" ]]; then tar="$src/cluster-files.tar.gz"
  elif [[ -f "$src" ]]; then tar="$src"
  elif [[ -d "$src" ]]; then : # detach 归档目录（只有身份，没有代理配置）
  else die "快照路径无效: $src"; fi

  local tmp; tmp="$(mktemp -d)"
  if [[ -n "$tar" ]]; then
    tar -xzf "$tar" -C "$tmp" \
      etc/kubernetes/kubelet.conf etc/kubernetes/ssl/ca.crt \
      etc/nginx/nginx.conf etc/kubernetes/manifests/nginx-proxy.yml \
      etc/kubernetes/kubelet-config.yaml etc/kubernetes/kubelet.env \
      etc/containerd/certs.d var/lib/kubelet/pki 2>/dev/null || true
    [[ -f "$tmp/etc/kubernetes/kubelet.conf" ]] || die "快照里没有 kubelet.conf: $tar"
    install -m 600 "$tmp/etc/kubernetes/kubelet.conf" "$dir/kubelet.conf.orig"
    install -m 600 "$tmp/etc/kubernetes/ssl/ca.crt" "$dir/ca.crt"
    [[ -f "$tmp/etc/nginx/nginx.conf" ]] && install -m 644 "$tmp/etc/nginx/nginx.conf" "$dir/nginx.conf"
    [[ -f "$tmp/etc/kubernetes/manifests/nginx-proxy.yml" ]] && install -m 644 "$tmp/etc/kubernetes/manifests/nginx-proxy.yml" "$dir/nginx-proxy.yml"
    [[ -f "$tmp/etc/kubernetes/kubelet-config.yaml" ]] && install -m 600 "$tmp/etc/kubernetes/kubelet-config.yaml" "$dir/kubelet-config.yaml"
    [[ -f "$tmp/etc/kubernetes/kubelet.env" ]] && install -m 600 "$tmp/etc/kubernetes/kubelet.env" "$dir/kubelet.env"
    [[ -d "$tmp/etc/containerd/certs.d" ]] && cp -a "$tmp/etc/containerd/certs.d" "$dir/certs.d" 2>/dev/null || true
    if [[ -d "$tmp/var/lib/kubelet/pki" ]]; then
      local p; p="$(readlink -f "$tmp/var/lib/kubelet/pki/kubelet-client-current.pem" 2>/dev/null || true)"
      [[ -f "$p" ]] || p="$(ls -1t "$tmp"/var/lib/kubelet/pki/kubelet-client-*.pem 2>/dev/null | head -1)"
      [[ -n "$p" && -f "$p" ]] && cat "$p" >"$dir/kubelet-client.pem"
    fi
  else
    install -m 600 "$src/kubelet.conf" "$dir/kubelet.conf.orig"
    install -m 600 "$src/ca.crt" "$dir/ca.crt"
    local p; p="$(ls -1t "$src"/pki/kubelet-client-*.pem 2>/dev/null | head -1)"
    [[ -n "$p" ]] && cat "$p" >"$dir/kubelet-client.pem"
  fi
  rm -rf "$tmp"

  [[ -n "$ngx" ]] && install -m 644 "$ngx" "$dir/nginx.conf"
  [[ -n "$mf"  ]] && install -m 644 "$mf"  "$dir/nginx-proxy.yml"
  [[ -f "$dir/kubelet-client.pem" ]] || die "快照里找不到客户端证书（pki/kubelet-client-*.pem）"
  [[ -f "$dir/nginx.conf" ]] || die "缺少 nginx.conf：请用 --nginx <文件> 指定该集群的代理配置"
  [[ -f "$dir/nginx-proxy.yml" ]] || die "缺少 nginx-proxy.yml：请用 --manifest <文件> 指定"
  rewrite_conf "$dir/kubelet.conf.orig" "$dir/kubelet.conf" "$dir/kubelet-client.pem"
  normalize_server "$dir/kubelet.conf"
  rm -f "$dir/kubelet.conf.orig"
}

cmd_stage() {
  local tag="" mode="" snap="" ngx="" mf=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --live) mode=live ;;
      --snapshot) mode=snapshot; shift; snap="${1:-}" ;;
      --nginx) shift; ngx="${1:-}" ;;
      --manifest) shift; mf="${1:-}" ;;
      -*) die "未知参数: $1" ;;
      *) tag="$1" ;;
    esac
    shift
  done
  [[ -n "$tag" ]] || die "用法: $SCRIPT_NAME stage <tag> --live | --snapshot <路径>"
  [[ -n "$mode" ]] || die "必须指定 --live 或 --snapshot"
  local dir; dir="$(idir "$tag")"
  step "固化身份: $tag（来源: $mode）"
  mkdir -p "$dir"
  if [[ "$mode" == live ]]; then collect_live "$dir"; else
    [[ -n "$snap" ]] || die "--snapshot 需要路径"
    collect_snapshot "$dir" "$snap" "$ngx" "$mf"
  fi
  write_env "$dir" "$tag"
  ok "已固化到 $dir"
  cmd_show "$tag"
}

# ---------- 展示 ----------
cmd_show() {
  local tag="${1:-}" dir; [[ -n "$tag" ]] || die "用法: $SCRIPT_NAME show <tag>"
  dir="$(idir "$tag")"; [[ -d "$dir" ]] || die "身份不存在: $tag"
  local cur; cur="$(current_tag)"
  step "身份详情: $tag$([[ "$tag" == "$cur" ]] && echo '   ← 当前生效')"
  printf '  %-18s %s\n' "server:"        "$(conf_server "$dir/kubelet.conf")"
  printf '  %-18s %s\n' "控制面(代理上游):" "$(env_get "$tag" CP_IPS || true)"
  printf '  %-18s %s\n' "CA 指纹:"        "$(env_get "$tag" CA_FP || true)"
  printf '  %-18s %s\n' "客户端证书 CN:"   "$(env_get "$tag" CLIENT_CN || true)"
  printf '  %-18s %s (%s 天)\n' "证书到期:" "$(env_get "$tag" CLIENT_NOTAFTER || true)" "$(cert_days_left "$dir/kubelet-client.pem")"
  printf '  %-18s %s\n' "固化时间:"       "$(env_get "$tag" STAGED_AT || true)"
  printf '  %-18s %s\n' "代理镜像/上游:"   "$(grep -cE 'server [0-9.]+:6443' "$dir/nginx.conf" 2>/dev/null || echo 0) 个上游"
}

cmd_list() {
  local cur; cur="$(current_tag)"
  step "身份库: $IDENTITY_ROOT（当前生效: ${cur:-无}）"
  local t
  while read -r t; do
    [[ -z "$t" ]] && continue
    local dir; dir="$(idir "$t")"
    printf '  %s%s%s\n' "$BOLD" "$t" "$NC"
    printf '     server      : %s\n' "$(conf_server "$dir/kubelet.conf")"
    printf '     代理上游    : %s\n' "$(env_get "$t" CP_IPS || true)"
    printf '     CA 指纹     : %s\n' "$(env_get "$t" CA_FP || true)"
    printf '     证书剩余    : %s 天（到期 %s）\n' "$(cert_days_left "$dir/kubelet-client.pem")" "$(env_get "$t" CLIENT_NOTAFTER || true)"
    printf '     固化时间    : %s\n' "$(env_get "$t" STAGED_AT || true)"
    [[ "$t" == "$cur" ]] && printf '     %s← 当前生效%s\n' "$GRN" "$NC"
  done < <(identity_tags)
  [[ -z "$(identity_tags)" ]] && warn "身份库为空，先用 stage 固化至少一套"
  return 0
}

# ---------- 校验 ----------
validate_identity() { # $1=tag ; 返回 0 表示可用于切换
  local tag="$1" dir; dir="$(idir "$tag")"
  [[ -d "$dir" ]] || { err "身份不存在: $tag（先 stage）"; return 1; }
  local f rc=0
  for f in kubelet.conf kubelet-client.pem ca.crt nginx.conf nginx-proxy.yml; do
    [[ -s "$dir/$f" ]] || { err "缺少 $dir/$f"; rc=1; }
  done
  [[ $rc -eq 0 ]] || return 1

  local fp_env fp_real; fp_env="$(env_get "$tag" CA_FP || true)"; fp_real="$(ca_fp "$dir/ca.crt")"
  if [[ -n "$fp_env" && "$fp_env" != "$fp_real" ]]; then err "identity.env 的 CA 指纹与 ca.crt 不一致"; rc=1; fi

  local host cn; host="$(hostname)"; cn="$(cert_cn "$dir/kubelet-client.pem")"
  [[ "$cn" == "system:node:$host" ]] || { err "客户端证书 CN=$cn，期望 system:node:$host"; rc=1; }
  openssl verify -CAfile "$dir/ca.crt" "$dir/kubelet-client.pem" >/dev/null 2>&1 \
    && ok "证书链自洽（客户端证书由本身份 CA 签发）" \
    || warn "openssl verify 未通过（若证书含 KeyUsage 限制可忽略，切换后以代理链校验为准）"

  local days; days="$(cert_days_left "$dir/kubelet-client.pem")"
  if [[ "$days" -lt 0 ]]; then
    err "客户端证书无法解析到期时间"; rc=1
  elif [[ "$days" -lt "$MIN_CERT_DAYS" ]]; then
    if [[ -n "$REJOIN_TOKEN" && -n "$REJOIN_CA_HASH" && -n "$REJOIN_URL" ]]; then
      warn "证书剩余 $days 天（<$MIN_CERT_DAYS），将先走 kubeadm join 重新发证"
      return 2   # 特殊返回码：需要先 rejoin
    fi
    err "证书剩余 $days 天（<$MIN_CERT_DAYS）。请提供 REJOIN_URL/REJOIN_TOKEN/REJOIN_CA_HASH 兜底，或用 mc01-node-join.sh join 重新发证"
    rc=1
  else
    ok "客户端证书剩余 $days 天（≥$MIN_CERT_DAYS）"
  fi
  return $rc
}

proxy_healthz() { curl -sk --max-time 6 "$PROXY_TEST_URL" 2>/dev/null; }

chain_ok() { # $1=cafile ；证明 127.0.0.1:6443 后面确实是该 CA 所属集群
  local out
  out="$(echo | timeout 8 openssl s_client -connect 127.0.0.1:6443 -CAfile "$1" -verify_return_error 2>&1 || true)"
  grep -q "Verify return code: 0 (ok)" <<<"$out"
}

api_code() { # 用“kubelet 实际加载的那份证书”请求目标集群：200=已注册，404=已认证未注册，401=认证失败
  curl -sk --max-time 6 --cert "$KUBELET_CLIENT_PEM" --key "$KUBELET_CLIENT_PEM" -o /dev/null -w '%{http_code}' \
    "https://127.0.0.1:6443/api/v1/nodes/$(hostname)" 2>/dev/null
}

wait_ready() { # $1=tag $2=超时秒
  local tag="$1" t="$2" dir; dir="$(idir "$tag")"
  local i=0 hz="" code=""
  while (( i < t )); do
    hz="$(proxy_healthz)"
    if [[ "$hz" == "ok" ]] && chain_ok "$dir/ca.crt"; then
      code="$(api_code)"
      [[ "$code" == "200" ]] && break
    fi
    sleep 2; i=$((i+2))
  done
  if [[ "$code" != "200" ]]; then
    err "等待 ${t}s 后节点仍未在 $tag 注册（healthz='${hz}'，用本机证书请求 API 返回 '${code}'）"
    case "$code" in
      401) err "→ 401：kubelet 使用的客户端证书不被 $tag 信任（检查 $KUBELET_CLIENT_PEM 是否属于该集群）" ;;
      404) err "→ 404：证书有效但节点对象未创建（kubelet 未完成注册，看 kubelet 日志）" ;;
      "")  err "→ 空：本地代理或 kubelet 未就绪" ;;
    esac
    info "排查: systemctl status kubelet --no-pager; journalctl -u kubelet -n 50 --no-pager"
    info "      journalctl -u kubelet --since '-5min' | grep -E 'Loading cert/key pair|rotation deadline'"
    return 1
  fi
  ok "本地代理 healthz=ok，证书链通过，且节点已在 $tag 注册（API 200）"
  # 打印 kubelet 本次启动实际加载的证书到期时间，并与身份库记录比对（防止再次拿错集群的证书）
  local since exp ident_exp
  since="$(systemctl show kubelet -p ActiveEnterTimestamp --value 2>/dev/null)"
  exp="$(journalctl -u kubelet --since "$since" --no-pager 2>/dev/null | grep -m1 'Certificate rotation deadline' | grep -oE 'expiration="[^"]+"' | cut -d'"' -f2)"
  ident_exp="$(env_get "$tag" CLIENT_NOTAFTER || true)"
  if [[ -n "$exp" && -n "$ident_exp" ]]; then
    if [[ "$(date -d "${exp%% +0000 UTC*}" +%s 2>/dev/null)" == "$(date -d "$ident_exp" +%s 2>/dev/null)" ]]; then
      ok "kubelet 实际加载的证书与身份 $tag 一致（到期 $exp）"
    else
      warn "kubelet 实际加载的证书到期 $exp 与身份库 $ident_exp 不一致，请检查 $KUBELET_CLIENT_PEM"
    fi
  elif [[ -n "$exp" ]]; then
    info "kubelet 实际加载的证书到期: $exp"
  fi
  return 0
}

# ---------- 证书兜底：重新 join 发证 ----------
rejoin_identity() { # $1=tag
  local tag="$1" dir; dir="$(idir "$tag")"
  info "兜底：对 $tag 重新执行 kubeadm join 以获取新证书（需 REJOIN_* ）"
  [[ -x "$JOIN_SCRIPT" ]] || die "找不到 $JOIN_SCRIPT"
  local mast; mast="$(env_get "$tag" MASTER || true)"
  [[ -n "$mast" ]] || die "身份里没有控制面 IP（MASTER），无法 rejoin"
  [[ $DRY_RUN -eq 1 ]] && { info "--dry-run: 跳过 rejoin"; return 0; }
  install -m 600 "$KUBELET_CONF" "$BACKUP_ROOT/pre-rejoin-kubelet.conf.$(date +%Y%m%d-%H%M%S)" 2>/dev/null || true
  rm -f "$KUBELET_CONF"
  MASTER="$mast" SERVER_OVERRIDE="$REJOIN_SERVER_OVERRIDE" \
  JOIN_URL="$REJOIN_URL" JOIN_TOKEN="$REJOIN_TOKEN" JOIN_TOKEN_CACERT_HASH="$REJOIN_CA_HASH" \
  ASSUME_YES=1 "$JOIN_SCRIPT" join || die "rejoin 失败，节点仍停在旧状态（可重试）"
  collect_live "$dir"; write_env "$dir" "$tag"
  ok "已用新证书刷新身份 $tag"
}

# ---------- 切换 ----------
cmd_switch() {
  local tag="" ; while [[ $# -gt 0 ]]; do
    case "$1" in
      --dry-run) DRY_RUN=1 ;;
      --force)   FORCE=1 ;;
      -*) die "未知参数: $1" ;;
      *) tag="$1" ;;
    esac; shift
  done
  [[ -n "$tag" ]] || die "用法: $SCRIPT_NAME switch <tag> [--dry-run]"
  need_root
  local dir; dir="$(idir "$tag")"
  local from; from="$(current_tag)"

  step "切换到 $tag（当前: ${from:-未知}）$( [[ $DRY_RUN -eq 1 ]] && echo '  [dry-run]' )"
  printf '  目标身份: %s\n' "$dir"
  printf '  目标 server: %s   代理上游: %s\n' "$(conf_server "$dir/kubelet.conf")" "$(env_get "$tag" CP_IPS || true)"

  local vr=0; validate_identity "$tag" || vr=$?
  if [[ $vr -eq 2 ]]; then
    rejoin_identity "$tag" || return 1
    validate_identity "$tag" || return 1
  elif [[ $vr -ne 0 ]]; then
    [[ $FORCE -eq 1 ]] && warn "--force：忽略校验失败继续" || return 1
  fi

  if [[ "$from" == "$tag" && $FORCE -eq 0 ]]; then
    ok "当前已经是 $tag，无需切换（加 --force 可强制重放）"
    return 0
  fi

  local t0 t_hygiene=0 t_start=0 t_ready=0; t0="$(date +%s)"
  if [[ $DRY_RUN -eq 1 ]]; then
    cat <<EOF

  ${BOLD}--dry-run 计划（不改动任何文件）${NC}
    1) 备份当前身份 → ${BACKUP_ROOT}/switch-<from>-<ts>/
    2) 清运行时残留：调用 ${JOIN_SCRIPT} hygiene（停 kubelet / 清容器沙箱 / CNI / BPF / 网卡 / nft）
    3) 落盘：kubelet.conf, ssl/ca.crt, nginx.conf, nginx-proxy.yml + 同步 --cert-dir 下的 kubelet-client-current.pem（certs.d 取并集）
    4) systemctl start kubelet
    5) 校验：healthz + 证书链 + 用 kubelet 实际加载的证书请求目标集群 API（200=已注册）
  预计耗时 40–60s
EOF
    return 0
  fi

  # 1) 备份当前身份
  step "1/4 备份当前身份"
  local bdir="$BACKUP_ROOT/switch-${from:-unknown}-$(date +%Y%m%d-%H%M%S)"
  mkdir -p "$bdir"
  cp -a "$KUBELET_CONF" "$bdir/kubelet.conf" 2>/dev/null || true
  cp -a "$CA_FILE" "$bdir/ca.crt" 2>/dev/null || true
  cp -a "$NGINX_CONF" "$bdir/nginx.conf" 2>/dev/null || true
  cp -a "$NGINX_MANIFEST" "$bdir/nginx-proxy.yml" 2>/dev/null || true
  cp -a /var/lib/kubelet/pki "$bdir/pki" 2>/dev/null || true
  ok "已备份到 $bdir"

  # 2) 清运行时残留
  step "2/4 清运行时残留"
  [[ -x "$JOIN_SCRIPT" ]] || die "缺少 $JOIN_SCRIPT（hygiene 依赖它）"
  "$JOIN_SCRIPT" hygiene || die "hygiene 失败"
  t_hygiene=$(( $(date +%s) - t0 ))

  # 3) 落盘目标身份
  step "3/4 落盘 $tag 身份"
  install -m 600 "$dir/kubelet.conf" "$KUBELET_CONF"
  mkdir -p "$CERT_DIR"; install -m 600 "$dir/ca.crt" "$CA_FILE"
  install -m 644 "$dir/nginx.conf" "$NGINX_CONF"
  mkdir -p "$MANIFEST_DIR"; install -m 644 "$dir/nginx-proxy.yml" "$NGINX_MANIFEST"
  # 关键：kubelet 开启证书轮转时，客户端证书实际从 --cert-dir 的 kubelet-client-current.pem 读取，
  #       kubeconfig 里的 client-certificate 路径不生效——必须同步这一份，否则会拿旧集群证书认证（401）
  mkdir -p "$KUBELET_PKI_DIR"
  install -m 600 "$dir/kubelet-client.pem" "$KUBELET_CLIENT_PEM.new"
  mv -f "$KUBELET_CLIENT_PEM.new" "$KUBELET_CLIENT_PEM"   # mv 替换软链本身，不写穿旧软链
  ok "客户端证书已同步到 $KUBELET_CLIENT_PEM"
  ok "kubelet.conf / ca.crt / nginx.conf / nginx-proxy.yml 已就位"
  if [[ -d "$dir/certs.d" ]]; then
    cp -a -n "$dir/certs.d/." "$CONTAINERD_CERTS_D/" 2>/dev/null || true
    ok "certs.d 已取并集（只增不删，共 $(find "$CONTAINERD_CERTS_D" -mindepth 1 -maxdepth 1 | wc -l) 项）"
  fi
  # 节点级配置：两边一致时不覆盖；不一致则告警（需要时用 --with-node-config 手工同步）
  if [[ -f "$dir/kubelet-config.yaml" && -f "$KUBELET_CONFIG" ]]; then
    if ! cmp -s "$dir/kubelet-config.yaml" "$KUBELET_CONFIG"; then
      warn "kubelet-config.yaml 与身份库版本不同（保留节点现用的那份；确认需要再用 mc01-join-admin.sh push-config 同步）"
    fi
  fi

  # 4) 启动并校验
  step "4/4 启动 kubelet 并校验"
  systemctl start kubelet || die "kubelet 启动失败"
  for i in $(seq 1 30); do systemctl is-active --quiet kubelet && break; sleep 1; done
  systemctl is-active --quiet kubelet || { err "kubelet 未 active"; journalctl -u kubelet -n 30 --no-pager; return 1; }
  ok "kubelet active"
  t_start=$(( $(date +%s) - t0 ))

  wait_ready "$tag" "$WAIT_TIMEOUT" || return 1
  t_ready=$(( $(date +%s) - t0 ))

  local listen10250=no i
  for i in $(seq 1 8); do   # 注意：kubelet 绑在 --node-ip 上（非 127.0.0.1），用 ss 判端口
    if ss -lnt 2>/dev/null | grep -qE '[:.]10250[[:space:]]'; then listen10250=yes; break; fi
    sleep 2
  done
  [[ "$listen10250" == yes ]] && ok "10250 已监听" || warn "10250 未监听（kubelet 服务端口；若持续未监听看 kubelet 日志）"

  local n; n="$(crictl_ ps -q 2>/dev/null | wc -l)"
  ok "本机容器: $n 个"
  if have jq; then
    crictl_ ps -o json 2>/dev/null | jq -r '.containers[]? | "    \(.metadata.name)  [\(.state)]"' | head -14
  else
    crictl_ ps --no-trunc 2>/dev/null | awk 'NR==1{next}{print "    " $4}' | head -14
  fi

  local ta; ta="$(date +%s)"
  printf '\n%s== 切换完成：%s → %s ==%s\n' "$BOLD" "${from:-未知}" "$tag" "$NC"
  printf '  清残留 %ss | kubelet 起 %ss | 就绪 %ss | 总耗时 %ss\n' "$t_hygiene" "$t_start" "$t_ready" "$((ta - t0))"
  printf '  回切: %s switch %s\n' "$SCRIPT_NAME" "${from:-<另一套>}"
  printf '  控制面确认: 在目标集群管理节点执行 ./mc01-join-admin.sh watch %s\n' "$(hostname)"
}

cmd_verify() {
  need_root
  local cur; cur="$(current_tag)"
  step "当前身份校验（生效: ${cur:-未识别}）"
  [[ -f "$KUBELET_CONF" ]] && ok "kubelet.conf 存在: server=$(conf_server "$KUBELET_CONF")" || err "缺少 $KUBELET_CONF"
  if [[ -f "$CA_FILE" ]]; then
    local fp; fp="$(ca_fp "$CA_FILE")"
    if [[ "$cur" == "unknown" || -z "$cur" ]]; then warn "当前 CA 指纹 $fp 不属于身份库任何一套"; else ok "CA 指纹匹配身份 $cur"; fi
  fi
  systemctl is-active --quiet kubelet && ok "kubelet active" || err "kubelet 未运行"
  local hz; hz="$(proxy_healthz)"; [[ "$hz" == "ok" ]] && ok "127.0.0.1:6443/healthz = ok" || err "本地代理 healthz=$hz"
  if [[ -n "$cur" && "$cur" != "unknown" ]]; then
    chain_ok "$(idir "$cur")/ca.crt" && ok "代理链路证书链校验通过（代理后面就是 $cur）" || err "证书链校验失败：代理后面可能不是 $cur"
  fi
  # 关键一致性检查：kubelet 实际加载的客户端证书（--cert-dir 下那份）必须与生效身份一致
  if [[ -f "$KUBELET_CLIENT_PEM" ]]; then
    if [[ -n "$cur" && "$cur" != "unknown" ]] && cmp -s "$KUBELET_CLIENT_PEM" "$(idir "$cur")/kubelet-client.pem"; then
      ok "kubelet 实际加载的证书与身份 $cur 一致"
    elif [[ -n "$cur" && "$cur" != "unknown" ]]; then
      err "kubelet 实际加载的证书与身份 $cur 不一致（$KUBELET_CLIENT_PEM 属于别的集群）→ 必定 401；用 switch --force 重放修复"
    else
      warn "无法判断 kubelet 加载的证书归属"
    fi
  else
    err "$KUBELET_CLIENT_PEM 不存在（kubelet 会认证失败）"
  fi
  local n; n="$(crictl_ ps -q 2>/dev/null | wc -l)"; ok "本机容器: $n 个"
  return 0
}

main() {
  mkdir -p "$TOOLS_DIR" "$LOG_DIR" "$BACKUP_ROOT" 2>/dev/null || true
  case "${1:-help}" in
    list)               cmd_list ;;
    stage)  shift;      cmd_stage "$@" ;;
    show)   shift;      cmd_show "$@" ;;
    switch) shift;      cmd_switch "$@" ;;
    verify)             cmd_verify ;;
    help|-h|--help)     usage ;;
    *) usage; exit 2 ;;
  esac
}
main "$@"
