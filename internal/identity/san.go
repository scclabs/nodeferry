package identity

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/url"
	"strings"
)

// SANPrefix 是形态统一写成 SAN 用的 URI 前缀：SAN 里放
// URI:nodeferry://node/<machine-id>（契约 §2.1）。
//
// 为什么用 URI SAN 而不是 CN：CN 在新一代校验器里已不参与身份判定（Go 从 1.15 起
// 只认 SAN），而 DNS/IP 型 SAN 表达不了"这是哪台机器"——节点 IP 会变、主机名可能重复。
// URI 型 SAN 既有固定的匹配语法，又能把 32 位十六进制锚点原样带过来，不需要任何额外编码。
const SANPrefix = "nodeferry://node/"

// sanHost 是 URI 的 host 段。固定成 "node" 是为了让"是 nodeferry 的身份 URI"这件事
// 一眼可判：scheme 相同但 host 不对的 URI 一律视为别的东西，避免误取。
const sanHost = "node"

// SANURI 生成写进证书/CSR 的身份 URI，先做 CanonicalMachineID。
//
// 单独成函数的原因：签发端（hub）与自检端（agent）必须生成**完全相同**的字符串，
// 否则 cert.URIs 里的值与原机算出来的值无法逐字节比较；把拼接收在一处是最省事的保证。
func SANURI(machineID string) (string, error) {
	id, err := CanonicalMachineID(machineID)
	if err != nil {
		return "", fmt.Errorf("generate identity SAN URI failed (expected form %s<machine-id>): %w", SANPrefix, err)
	}
	return SANPrefix + id, nil
}

// MachineIDFromURLs 从一组 URI SAN 里取出 machine-id（cert 与 CSR 共用）。
//
// 规则（与契约 §2.1 的"唯一口径"一致）：
//   - 没有匹配的 URI 就报错——缺失身份不能被当作"未知"放过，否则等于允许没有身份的连接；
//   - 多于一个匹配的 URI 不报错，但它们必须指向同一个 machine-id。为什么容忍重复：
//     证书重新签发时可能同时带上新旧 URI，硬性禁止会让续期平白失败；为什么要求一致：
//     两个不同的 machine-id 说明这份证书没有唯一身份，无法回答"这是哪台机器"。
func MachineIDFromURLs(uris []*url.URL) (string, error) {
	found := ""
	for _, u := range uris {
		// scheme 不匹配的 URI 属于别人的命名空间（将来可能有别的用途），跳过而不是报错。
		if u == nil || !strings.EqualFold(u.Scheme, "nodeferry") {
			continue
		}
		if !strings.EqualFold(u.Host, sanHost) {
			return "", fmt.Errorf("the URI %q in the SAN uses the nodeferry scheme, but its host is %q instead of %q: the identity URI has only one valid form, %s<machine-id>; other forms cannot yield an identity, so reissue", u.String(), u.Host, sanHost, SANPrefix)
		}
		id, err := CanonicalMachineID(strings.TrimPrefix(u.Path, "/"))
		if err != nil {
			return "", fmt.Errorf("cannot extract machine-id from the URI %q in the SAN: %w", u.String(), err)
		}
		if found == "" {
			found = id
			continue
		}
		if found != id {
			return "", fmt.Errorf("the SAN has several nodeferry identity URIs pointing at different machine-ids (%s and %s): a certificate can carry only one identity, otherwise the hub cannot tell which machine to dispatch actions to", found, id)
		}
	}
	if found == "" {
		return "", fmt.Errorf("the SAN has no identity URI of the form %s<machine-id>: a client certificate must carry the machine-id (the hub admission and pre-registration lists are both keyed by it); generate it with identity.SANURI and reissue", SANPrefix)
	}
	return found, nil
}

// MachineIDFromCert 从已解析的证书里取出 machine-id。
func MachineIDFromCert(cert *x509.Certificate) (string, error) {
	if cert == nil {
		return "", fmt.Errorf("certificate is nil: first parse the PEM into *x509.Certificate with identity.ParseCertPEM, then read the identity")
	}
	return MachineIDFromURLs(cert.URIs)
}

// MachineIDFromCSR 从证书签名请求里取出 machine-id。
//
// 与 MachineIDFromCert 共用一套解析：CSR 与证书的 SAN 结构都是 []*url.URL，
// 各写一份迟早会在"重复 URI 算不算合法"这类细节上分叉。
func MachineIDFromCSR(csr *x509.CertificateRequest) (string, error) {
	if csr == nil {
		return "", fmt.Errorf("CSR is nil: cannot extract the machine-id")
	}
	return MachineIDFromURLs(csr.URIs)
}

// MachineIDFromCertPEM 从 PEM 字节直接取 machine-id（hub 侧校验节点出示的证书时最常用）。
func MachineIDFromCertPEM(certPEM []byte) (string, error) {
	cert, err := ParseCertPEM(certPEM)
	if err != nil {
		return "", err
	}
	return MachineIDFromCert(cert)
}

// ParseCertPEM 解析单张 PEM 证书。
//
// 只解第一个 PEM 块：证书链文件（叶子在前）与单证书文件都能用，而"取链里哪一张"
// 由调用方决定——本包不替它猜，猜错会把身份锚到 CA 上（CA 的 SAN 里没有 machine-id，
// 于是错误信息会指向 CA 而不是叶子的签发问题，白白绕一圈）。
func ParseCertPEM(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, fmt.Errorf("not a valid PEM certificate: the -----BEGIN CERTIFICATE----- block is missing (a common cause is treating DER binary, base64 from a kubeconfig, or an empty file as PEM)")
	}
	// openssl 的 "TRUSTED CERTIFICATE" 与标准 "CERTIFICATE" 的 body 相同，一并以证书处理；
	// 其它类型（如私钥、CSR）直接给出类型名，比 x509 的 "malformed certificate" 好照做。
	switch block.Type {
	case "CERTIFICATE", "TRUSTED CERTIFICATE":
	default:
		return nil, fmt.Errorf("the PEM block type is %q, not a certificate: identity.ParseCertPEM only accepts CERTIFICATE (check that the certificate and key files are not swapped)", block.Type)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse certificate DER failed: %w", err)
	}
	return cert, nil
}

// ParseCSRPEM 解析 PEM 文本里的证书请求（CSR）。
//
// 与 ParseCertPEM 同形、同样只解第一个块：CSR 是 agent 提交的**输入**，
// hub 要先把它的 machine-id 读出来，才能核对"这枚 token 是发给哪台机器的"。
// 这里不做签名校验——校验由 identity.CA.IssueClientFromCSR 在真正签发那一步做
// （那里的 CheckSignature 是必须的；这一步只是读一个字段）。
func ParseCSRPEM(csrPEM []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(csrPEM)
	if block == nil {
		return nil, fmt.Errorf("not a valid PEM CSR: the -----BEGIN CERTIFICATE REQUEST----- block is missing (the agent should submit PEM text, not DER or base64)")
	}
	switch block.Type {
	case "CERTIFICATE REQUEST", "NEW CERTIFICATE REQUEST":
	default:
		return nil, fmt.Errorf("the PEM block type is %q, not a CSR: identity.ParseCSRPEM only accepts CERTIFICATE REQUEST", block.Type)
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CSR DER failed: %w", err)
	}
	return csr, nil
}
