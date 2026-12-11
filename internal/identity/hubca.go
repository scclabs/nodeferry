package identity

// 本文件是"hub 的 CA + 服务端证书四件套"的**唯一成文处**：`nodeferry ca init` 与
// `nodeferry hub init` 都调这里（设计稿 §6.1 的"只有一条路径"）。
//
// 为什么规则住在 identity 而不是命令行层：SAN 取 listen.address、已存在即整体拒绝、
// **绝不留半套**——这三条都是身份契约的一部分；`hub init` 只是把这一步编排进去，
// 不该重写一遍（写两遍的结果是"两条命令对同一份文件的处置不同"）。

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// CAFiles 是 hub 侧四件套的落点。
type CAFiles struct {
	CACert     string
	CAKey      string
	ServerCert string
	ServerKey  string
}

// Paths 按固定顺序返回四个落点（预检、报错、回显都用这一份顺序）。
func (f CAFiles) Paths() []string { return []string{f.CACert, f.CAKey, f.ServerCert, f.ServerKey} }

// ErrCAExists 表示四件套已经齐了：调用方应当**复用**，而不是重建。
//
// 单独一个哨兵错误是为了让 `hub init` 能把"重跑"与"出错"分开：复用是正常路径（幂等），
// 而任何别的错误都要停下来让人看。
var ErrCAExists = errors.New("the hub CA and server certificate already exist")

// InitHubCA 生成四件套，返回 CA 指纹（agent 的信任锚）。
//
// 三条处置（与 `ca init` 完全一致，因为它们就是同一份实现）：
//
//   - 四件套齐全   → 返回 ErrCAExists，**不覆盖**（换 CA 会让所有已签发证书立刻失效）；
//   - 一件都没有   → 生成；
//   - 只齐一部分   → 报错。绝不留半套：CA 换了而服务端证书还是旧的，会让所有 agent 连不上，
//     而故障现象（"hub 证书不可信"）离真正的原因很远。
func InitHubCA(files CAFiles, cn string, hosts []string) (fingerprint string, err error) {
	present := 0
	for _, p := range files.Paths() {
		switch _, statErr := os.Stat(p); {
		case statErr == nil:
			present++
		case os.IsNotExist(statErr):
			// 缺一个就是缺一个，继续数
		default:
			return "", fmt.Errorf("check whether %s exists failed: %w", p, statErr)
		}
	}
	switch {
	case present == 4:
		return "", ErrCAExists
	case present > 0:
		return "", fmt.Errorf("only part of the four-file certificate set exists (%d/%d): `ca init` neither overwrites existing certificates nor fills in a partial set; "+
			"if the CA is replaced while the server certificate is still the old one, every agent loses connectivity, and the symptom is far from the cause. "+
			"to start over, first back up and delete these four files manually: %v", present, len(files.Paths()), files.Paths())
	}

	ca, err := NewCA(cn)
	if err != nil {
		return "", err
	}
	if err := ca.SaveNew(files.CACert, files.CAKey); err != nil {
		return "", err
	}
	certPEM, keyPEM, err := ca.IssueServer(hosts, DefaultLeafValidity)
	if err != nil {
		return "", err
	}
	if err := SaveCertKey(files.ServerCert, files.ServerKey, certPEM, keyPEM); err != nil {
		return "", err
	}
	return Fingerprint(ca.CertPEM)
}

// VerifyHubCA 读回四件套并检查它们**彼此匹配**：CA 确实是 CA、私钥与证书是一对、
// 服务端证书确实由这份 CA 签发。
//
// 用途是自检（`hub init` 的复用分支与 `agent doctor` 的排障）：文件都在 ≠ 这套证书能用，
// 而"文件都在但配不上"正是手工搬文件最容易留下的状态。
func VerifyHubCA(files CAFiles) error {
	ca, err := LoadCA(files.CACert, files.CAKey)
	if err != nil {
		return err
	}
	serverPEM, err := os.ReadFile(files.ServerCert)
	if err != nil {
		return fmt.Errorf("read server certificate %s: %w", files.ServerCert, err)
	}
	leaf, err := ParseCertPEM(serverPEM)
	if err != nil {
		return fmt.Errorf("parse server certificate %s: %w", files.ServerCert, err)
	}
	if err := leaf.CheckSignatureFrom(ca.Cert); err != nil {
		return fmt.Errorf("server certificate %s was not issued by %s (the CA was replaced or the wrong file was moved): %w",
			files.ServerCert, files.CACert, err)
	}
	if _, err := tls.LoadX509KeyPair(files.ServerCert, files.ServerKey); err != nil {
		return fmt.Errorf("server certificate and private key do not match (%s / %s): %w", files.ServerCert, files.ServerKey, err)
	}
	return nil
}

// RenewServerCert 用现有 CA 重签 hub 的服务端证书（新私钥、新序列号，有效期 DefaultLeafValidity）。
// SAN 继承现有证书，extraHosts 追加新名字。CA 不动：agent 的信任锚是 CA 指纹，所以已入网节点无需重新入网。
// 落盘：新私钥与新证书先写进同目录的临时文件并自检，全部成功后才 rename，先私钥后证书——证书是提交点，读到新证书时它的私钥必已就位。
// 两次 rename 之间崩溃会留下不配对的文件；hub 启动时 LoadX509KeyPair 会明确报错，再跑一次续期即可。
func RenewServerCert(files CAFiles, extraHosts ...string) (*x509.Certificate, error) {
	ca, err := LoadCA(files.CACert, files.CAKey)
	if err != nil {
		return nil, err
	}
	oldPEM, err := os.ReadFile(files.ServerCert)
	if err != nil {
		return nil, fmt.Errorf("read server certificate %s: %w", files.ServerCert, err)
	}
	old, err := ParseCertPEM(oldPEM)
	if err != nil {
		return nil, fmt.Errorf("parse server certificate %s: %w", files.ServerCert, err)
	}
	names := map[string]bool{}
	for _, ip := range old.IPAddresses {
		names[ip.String()] = true
	}
	for _, d := range old.DNSNames {
		names[d] = true
	}
	if len(extraHosts) > 0 {
		extra, err := cleanHosts(extraHosts)
		if err != nil {
			return nil, err
		}
		for _, h := range extra {
			names[h] = true
		}
	}
	certPEM, keyPEM, err := ca.IssueServer(slices.Sorted(maps.Keys(names)), DefaultLeafValidity)
	if err != nil {
		return nil, err
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return nil, fmt.Errorf("renewed certificate and key do not pair: %w", err)
	}
	leaf, err := ParseCertPEM(certPEM)
	if err != nil {
		return nil, err
	}
	keyTmp, err := stageFile(files.ServerKey, keyPEM, fileModeKey)
	if err != nil {
		return nil, err
	}
	certTmp, err := stageFile(files.ServerCert, certPEM, fileModeCert)
	if err != nil {
		_ = os.Remove(keyTmp)
		return nil, err
	}
	if err := os.Rename(keyTmp, files.ServerKey); err != nil {
		_ = os.Remove(keyTmp)
		_ = os.Remove(certTmp)
		return nil, fmt.Errorf("replace server private key %s: %w", files.ServerKey, err)
	}
	if err := os.Rename(certTmp, files.ServerCert); err != nil {
		_ = os.Remove(certTmp)
		return nil, fmt.Errorf("replace server certificate %s after its key was replaced: %w (the two files no longer pair; rerun the renewal)", files.ServerCert, err)
	}
	return leaf, nil
}

// stageFile 把数据写进目标同目录的临时文件，并把权限显式设为 mode（不受 umask 影响）；rename 由调用方做。
func stageFile(target string, data []byte, mode fs.FileMode) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".*.tmp")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// VerifyServerCoversHost 检查服务端证书的 SAN 是否覆盖 host，不覆盖就报错。
//
// 为什么必须单独做这一条：VerifyHubCA 只验"四件套彼此匹配"（这把 CA 签了这张叶子、私钥配得上），
// **不验 SAN**。于是"配置里的 listen.address 被人改过、证书还是老 SAN"这种现场能一路走完：
// 服务起得来、自检也过，但每个 agent 都因 ServerName 对不上而握手失败——症状离原因很远。
// listen.address 现在是人工给的（`--listen`），所以复用既有证书时必须把这一条显式核对一遍。
func VerifyServerCoversHost(files CAFiles, host string) error {
	host = strings.TrimSpace(host)
	if host == "" {
		return errors.New("cannot verify the server certificate against listen.address: the address to check is empty")
	}
	certPEM, err := os.ReadFile(files.ServerCert)
	if err != nil {
		return fmt.Errorf("read server certificate %s: %w", files.ServerCert, err)
	}
	leaf, err := ParseCertPEM(certPEM)
	if err != nil {
		return fmt.Errorf("parse server certificate %s: %w", files.ServerCert, err)
	}
	if err := leaf.VerifyHostname(host); err == nil {
		return nil
	}
	return fmt.Errorf("server certificate %s does not cover listen.address %s (its SAN is %s): agents verify the name they dial, so every node would fail the handshake; "+
		"either keep the address this certificate was issued for, or regenerate the set deliberately (stop the hub, back up and delete %s, then rerun hub init — a new CA also means every agent must enroll again)",
		files.ServerCert, host, sanList(leaf), strings.Join(files.Paths(), " "))
}

// sanList 把证书里的 SAN 列成一行，进错误信息——"证书到底写了什么"是这类报错最该回答的问题。
func sanList(cert *x509.Certificate) string {
	items := make([]string, 0, len(cert.IPAddresses)+len(cert.DNSNames))
	for _, ip := range cert.IPAddresses {
		items = append(items, ip.String())
	}
	items = append(items, cert.DNSNames...)
	if len(items) == 0 {
		return "(none)"
	}
	return strings.Join(items, ", ")
}

// 到期预警阈值：服务端 30 天留出续期排期的时间；CA 180 天，因为 CA 到期等于全网重新入网。
const (
	ExpiryWarnLeaf = 30 * 24 * time.Hour
	ExpiryWarnCA   = 180 * 24 * time.Hour
)

// NamedCert 是待检查的证书：Role 为 "ca" 或 "server"，Path 只用于指明文件。
type NamedCert struct {
	Role, Path string
	Cert       *x509.Certificate
}

// ExpiryWarning 是一条预警：Expired 为真表示已过期，否则是剩余不足阈值。
type ExpiryWarning struct {
	Expired    bool
	Role, Path string
	NotAfter   time.Time
	Remaining  time.Duration
}

// ExpiryWarnings 按输入顺序返回需要预警的证书（纯函数：不读文件、不写日志）。
func ExpiryWarnings(now time.Time, certs []NamedCert) []ExpiryWarning {
	var out []ExpiryWarning
	for _, c := range certs {
		window := ExpiryWarnLeaf
		if c.Role == "ca" {
			window = ExpiryWarnCA
		}
		left := c.Cert.NotAfter.Sub(now)
		if left >= window {
			continue
		}
		out = append(out, ExpiryWarning{Expired: left < 0, Role: c.Role, Path: c.Path, NotAfter: c.Cert.NotAfter, Remaining: left})
	}
	return out
}

// CAFingerprintFile 读 ca.crt 算指纹。
//
// 复用既有 CA 时也要把信任锚报出来：agent 入网时校验的就是这个值（身份契约 §2.2），
// "重跑所以不打印"会让操作者以为指纹变了。
func CAFingerprintFile(path string) (string, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read CA certificate %s: %w", path, err)
	}
	fp, err := Fingerprint(pem)
	if err != nil {
		return "", fmt.Errorf("compute fingerprint of %s: %w", path, err)
	}
	return fp, nil
}
