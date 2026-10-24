// Package nodefacts 采集节点本地的运行时事实。
//
// 设计要点：
//   - **一次 SSH 往返**取全部事实（bash 版按检查项来回连，慢且易错）；
//   - 事实以 key<TAB>value 输出，Go 侧严格解析：缺关键项直接报错，而不是像 bash 那样
//     "变量为空 → 比较通过"（那正是假绿灯的成因）；
//   - 证书只在节点上 base64 取出 PEM，**解析与指纹计算全在 Go 里做**，不依赖节点 openssl。
package nodefacts

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/sshx"
)

// Executor 是采集所需的 SSH 能力（RunScript 执行内嵌的只读采集脚本）。
type Executor interface {
	Run(ctx context.Context, host string, argv ...string) (sshx.Result, error)
	RunScript(ctx context.Context, host, script string) (sshx.Result, error)
}

// Facts 是单台节点的本地事实。
type Facts struct {
	Host           string    `json:"host"`
	Hostname       string    `json:"hostname"`
	CollectedAt    time.Time `json:"collectedAt"`
	KubeletState   string    `json:"kubeletState"` // active / inactive / failed / unknown
	DiskFreeMB     int       `json:"diskFreeMB"`
	StagingMB      int       `json:"stagingMB"`
	IdentityStores []string  `json:"identityStores"`

	// CAFingerprint 是节点 /etc/kubernetes/ssl/ca.crt 的公钥 sha256（节点实际信任的集群 CA）。
	CAFingerprint string `json:"caFingerprint"`
	// ClientCertNotAfter / ClientCertCN 是 kubelet 实际加载的客户端证书信息。
	ClientCertNotAfter time.Time `json:"clientCertNotAfter"`
	ClientCertCN       string    `json:"clientCertCN"`
	// CertDaysLeft 为负数表示已过期。
	CertDaysLeft int `json:"certDaysLeft"`

	// ProxyUpstreams 是 nginx-proxy 的 upstream 列表（排序去重）。
	ProxyUpstreams []string `json:"proxyUpstreams"`
	// KubeletServer 是 kubelet.conf 里的 server（worker 通常为 https://localhost:6443）。
	KubeletServer string `json:"kubeletServer"`

	KubeletVersion    string `json:"kubeletVersion"`
	ContainerdVersion string `json:"containerdVersion"`
	RuncVersion       string `json:"runcVersion"`
}

// collectScript 是唯一在节点上执行的脚本：只读、幂等、不依赖 openssl。
const collectScript = `set -u
b64() { [ -r "$1" ] && base64 -w0 "$1" 2>/dev/null || true; }
kv() { printf '%s\t%s\n' "$1" "$2"; }
kv hostname "$(hostname 2>/dev/null)"
kv kubelet_state "$(systemctl is-active kubelet 2>/dev/null || true)"
kv disk_free_mb "$(df -Pm / 2>/dev/null | awk 'NR==2{print $4}')"
kv staging_mb "$(du -sm /root/tools/staging 2>/dev/null | cut -f1)"
kv identities "$(ls /etc/kubernetes-identities 2>/dev/null | tr '\n' ',')"
kv ca_b64 "$(b64 /etc/kubernetes/ssl/ca.crt)"
kv client_b64 "$(b64 /var/lib/kubelet/pki/kubelet-client-current.pem)"
kv upstreams "$(awk '/^[[:space:]]*server[[:space:]]+[0-9.]+:6443/ {for(i=1;i<=NF;i++) if ($i ~ /:6443;?$/) {gsub(/;/,"",$i); print $i}}' /etc/nginx/nginx.conf 2>/dev/null | cut -d: -f1 | sort -u | tr '\n' ',')"
kv kubelet_server "$(awk '/^[[:space:]]*server:/{print $2; exit}' /etc/kubernetes/kubelet.conf 2>/dev/null)"
kv kubelet_version "$(kubelet --version 2>/dev/null | awk '{print $2}')"
kv containerd_version "$(containerd --version 2>/dev/null | awk '{print $3}')"
kv runc_version "$(runc --version 2>/dev/null | head -1 | awk '{print $3}')"
exit 0
`

// Collect 采集一台节点的事实。
func Collect(ctx context.Context, ex Executor, host string) (Facts, error) {
	res, err := ex.RunScript(ctx, host, collectScript)
	if err != nil {
		return Facts{}, err
	}
	kv, err := parseKV(res.Stdout)
	if err != nil {
		return Facts{}, fmt.Errorf("解析 %s 的采集输出: %w", host, err)
	}
	f := Facts{
		Host:              host,
		CollectedAt:       time.Now(),
		Hostname:          kv["hostname"],
		KubeletState:      orUnknown(kv["kubelet_state"]),
		DiskFreeMB:        atoi(kv["disk_free_mb"]),
		StagingMB:         atoi(kv["staging_mb"]),
		IdentityStores:    splitCSV(kv["identities"]),
		ProxyUpstreams:    splitCSV(kv["upstreams"]),
		KubeletServer:     kv["kubelet_server"],
		KubeletVersion:    kv["kubelet_version"],
		ContainerdVersion: kv["containerd_version"],
		RuncVersion:       kv["runc_version"],
	}

	// CA 指纹：节点上没有 ca.crt 时留空，由上层给出明确 FAIL（而不是静默通过）。
	if b64 := kv["ca_b64"]; b64 != "" {
		pemBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return f, fmt.Errorf("解码 %s 的 ca.crt: %w", host, err)
		}
		fp, err := FingerprintFromCertPEM(pemBytes)
		if err != nil {
			return f, fmt.Errorf("计算 %s 的 CA 指纹: %w", host, err)
		}
		f.CAFingerprint = fp
	}

	if b64 := kv["client_b64"]; b64 != "" {
		pemBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return f, fmt.Errorf("解码 %s 的客户端证书: %w", host, err)
		}
		cert, err := parseCert(pemBytes)
		if err != nil {
			return f, fmt.Errorf("解析 %s 的客户端证书: %w", host, err)
		}
		f.ClientCertNotAfter = cert.NotAfter
		f.ClientCertCN = cert.Subject.CommonName
		f.CertDaysLeft = int(time.Until(cert.NotAfter).Hours() / 24)
	}
	return f, nil
}

// FingerprintFromCertPEM 与 cluster 包同算法：证书公钥 DER 的 sha256。
func FingerprintFromCertPEM(certPEM []byte) (string, error) {
	cert, err := parseCert(certPEM)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return "", fmt.Errorf("序列化公钥: %w", err)
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

// KubeadmJoinTokenHashFromPEM 返回 kubeadm 的 --discovery-token-ca-cert-hash 值。
//
// 真机核对过（2026-10-24，mlops 控制面）：
//
//	kubeadm token create --print-join-command  → sha256:9b36ca80…（= 公钥 SPKI 的 sha256）
//	openssl x509 -pubkey | pkey -pubin -outform der | sha256sum → 同上
//	openssl x509 -outform der | sha256sum（证书整体 DER）      → sha256:df31572f…（**不是**这个）
//
// 也就是说这个值恰好等于注册表里用于识别集群的 CA 指纹（FingerprintFromCertPEM）。
// 早期实现误用"证书 DER 的 sha256"，被 target-prep 的
// "token 的 CA hash 不属于目标集群" 门禁当场拦下——门禁的作用正在于此。
func KubeadmJoinTokenHashFromPEM(certPEM []byte) (string, error) {
	fp, err := FingerprintFromCertPEM(certPEM)
	if err != nil {
		return "", err
	}
	return "sha256:" + fp, nil
}

func parseCert(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, errors.New("不是合法的 PEM 证书")
	}
	return x509.ParseCertificate(block.Bytes)
}

// parseKV 解析 key<TAB>value 行；值里允许出现 '='（只按第一个 TAB 切分）。
func parseKV(out string) (map[string]string, error) {
	kv := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		i := strings.IndexByte(line, '\t')
		if i < 0 {
			// 采集脚本偶发输出（如 systemctl 警告）不致命，但记录下来便于排查
			kv["__unparsed"] = strings.TrimSpace(kv["__unparsed"] + " | " + line)
			continue
		}
		kv[strings.TrimSpace(line[:i])] = line[i+1:]
	}
	if _, ok := kv["kubelet_state"]; !ok {
		return nil, fmt.Errorf("输出缺少 kubelet_state 字段（原始输出片段: %.120q）", out)
	}
	return kv, nil
}

func splitCSV(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	parts := strings.Split(strings.Trim(s, ","), ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return strings.TrimSpace(s)
}
