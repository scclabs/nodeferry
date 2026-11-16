package identity

// 本文件是"hub 的 CA + 服务端证书四件套"的**唯一成文处**：`nodeferry ca init` 与
// `nodeferry hub init` 都调这里（设计稿 §6.1 的"只有一条路径"）。
//
// 为什么规则住在 identity 而不是命令行层：SAN 取 listen.address、已存在即整体拒绝、
// **绝不留半套**——这三条都是身份契约的一部分；`hub init` 只是把这一步编排进去，
// 不该重写一遍（写两遍的结果是"两条命令对同一份文件的处置不同"）。

import (
	"crypto/tls"
	"errors"
	"fmt"
	"os"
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
