package identity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// testCA 造一张测试用 CA。签名用例几乎都要"一张能签发的 CA"，
// 集中在一处可以避免每个用例各写一遍错误处理。
func testCA(t *testing.T) *CA {
	t.Helper()
	ca, err := NewCA("nodeferry-test-ca")
	if err != nil {
		t.Fatalf("生成测试 CA 失败: %v", err)
	}
	return ca
}

// parseCert 是测试里解析证书的短手（生产代码用 ParseCertPEM）。
func parseCert(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	cert, err := ParseCertPEM(certPEM)
	if err != nil {
		t.Fatalf("解析证书失败: %v", err)
	}
	return cert
}

// hasEKU 判断证书的 ExtKeyUsage 里是否包含期望用途。
func hasEKU(cert *x509.Certificate, want x509.ExtKeyUsage) bool {
	for _, eku := range cert.ExtKeyUsage {
		if eku == want {
			return true
		}
	}
	return false
}

// TestNewCA 盯住 CA 证书的形态：自签、IsCA、能签发的 KeyUsage、10 年有效期。
func TestNewCA(t *testing.T) {
	before := time.Now()
	ca := testCA(t)
	after := time.Now()

	if !ca.Cert.IsCA {
		t.Error("CA 证书的 IsCA 必须为 true，否则签出的叶子在链校验里过不了")
	}
	if ca.Cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Error("CA 证书的 KeyUsage 必须含 CertSign")
	}
	if ca.Cert.KeyUsage&x509.KeyUsageCRLSign == 0 {
		t.Error("CA 证书的 KeyUsage 必须含 CRLSign")
	}
	if !ca.Cert.BasicConstraintsValid {
		t.Error("CA 证书必须带 BasicConstraints（IsCA 只有在它有效时才被信任）")
	}
	if ca.Cert.Subject.CommonName != "nodeferry-test-ca" {
		t.Errorf("CA 的 CommonName = %q，期望 nodeferry-test-ca", ca.Cert.Subject.CommonName)
	}
	// 自签：用自己的公钥验自己的签名。
	if err := ca.Cert.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("CA 证书不是自签的（自验签名失败）: %v", err)
	}
	if ca.Cert.PublicKeyAlgorithm != x509.ECDSA || ca.Cert.PublicKey.(*ecdsa.PublicKey).Curve != elliptic.P256() {
		t.Errorf("CA 应为 ECDSA P-256，实际 %v", ca.Cert.PublicKeyAlgorithm)
	}

	// 有效期按契约是 10 年；用"签发时刻前后"夹住，避免依赖时间精度。
	// 证书里的时间是秒级精度（x509 编码如此），所以两侧各放宽 1 秒，避免秒以下截断造成的假失败。
	if ca.Cert.NotAfter.Before(before.Add(DefaultCAValidity).Add(-time.Second)) || ca.Cert.NotAfter.After(after.Add(DefaultCAValidity).Add(time.Second)) {
		t.Errorf("CA 的 NotAfter = %v，期望约等于 %v（DefaultCAValidity=%v）",
			ca.Cert.NotAfter, before.Add(DefaultCAValidity), DefaultCAValidity)
	}
	// NotBefore 必须早于此刻：节点时钟略慢时，刚签发的证书不能因为"尚未生效"被拒。
	if !ca.Cert.NotBefore.Before(before) {
		t.Errorf("CA 的 NotBefore = %v，应早于签发时刻 %v（留时钟偏移余量）", ca.Cert.NotBefore, before)
	}

	if len(ca.CertPEM) == 0 || len(ca.KeyPEM) == 0 {
		t.Error("CA 必须同时持有证书与私钥的 PEM")
	}
	// 私钥 PEM 必须能被自己解析回来（否则 SaveNew 落盘的就是废文件）。
	if _, err := ParseKeyPEM(ca.KeyPEM); err != nil {
		t.Errorf("CA 的 KeyPEM 无法解析: %v", err)
	}
}

// TestNewCARejectsEmptyCommonName 证明空 CN 被拒绝：留空会导致事后无法辨认签发者。
func TestNewCARejectsEmptyCommonName(t *testing.T) {
	for _, cn := range []string{"", "   "} {
		if _, err := NewCA(cn); err == nil {
			t.Errorf("NewCA(%q) 应当报错", cn)
		}
	}
}

// TestCASaveLoadRoundTrip 覆盖 NewCA → SaveNew → LoadCA 这条真机路径，并断言文件权限。
func TestCASaveLoadRoundTrip(t *testing.T) {
	ca := testCA(t)
	dir := filepath.Join(t.TempDir(), "pki")
	certPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")

	if err := ca.SaveNew(certPath, keyPath); err != nil {
		t.Fatalf("SaveNew 失败: %v", err)
	}

	loaded, err := LoadCA(certPath, keyPath)
	if err != nil {
		t.Fatalf("LoadCA 失败: %v", err)
	}
	if !bytes.Equal(loaded.CertPEM, ca.CertPEM) {
		t.Error("往返后证书 PEM 字节不一致")
	}
	if loaded.Cert.Subject.CommonName != ca.Cert.Subject.CommonName {
		t.Errorf("往返后 CN 不一致：%q vs %q", loaded.Cert.Subject.CommonName, ca.Cert.Subject.CommonName)
	}
	// 私钥必须逐字节一致：比较 DER 而不是 PEM 文本，避免换行/头尾差异造成的假失败。
	origDER, err := x509.MarshalECPrivateKey(ca.Key)
	if err != nil {
		t.Fatalf("序列化原始私钥失败: %v", err)
	}
	loadedDER, err := x509.MarshalECPrivateKey(loaded.Key)
	if err != nil {
		t.Fatalf("序列化加载的私钥失败: %v", err)
	}
	if !bytes.Equal(origDER, loadedDER) {
		t.Error("往返后私钥不一致")
	}

	if runtime.GOOS == "windows" {
		t.Log("windows 上不校验 unix 权限位")
		return
	}
	assertPerm(t, dir, 0o700, "CA 目录")
	assertPerm(t, certPath, 0o644, "CA 证书")
	assertPerm(t, keyPath, 0o600, "CA 私钥")
}

// assertPerm 断言路径的权限位恰好是 want。
//
// "恰好"是刻意的：0600 与 0640 在 ls 里都"只有自己可写"，但后者让同组用户能读走 CA 私钥。
func assertPerm(t *testing.T, path string, want os.FileMode, what string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s 失败: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s（%s）的权限是 %#o，期望 %#o", what, path, got, want)
	}
}

// TestSaveNewRefusesOverwrite 是本次改动的核心保护：第二次必须失败，且**原文件字节不变**。
//
// 只断言"报错"是不够的：一个先截断再报错的实现也能通过那种断言，
// 但它已经把 CA 私钥毁掉了。
func TestSaveNewRefusesOverwrite(t *testing.T) {
	ca := testCA(t)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")

	if err := ca.SaveNew(certPath, keyPath); err != nil {
		t.Fatalf("首次 SaveNew 失败: %v", err)
	}
	certBefore := readFile(t, certPath)
	keyBefore := readFile(t, keyPath)

	other := testCA(t)
	err := other.SaveNew(certPath, keyPath)
	if err == nil {
		t.Fatal("第二次 SaveNew 必须失败（覆盖 CA 会让所有已签发证书失效）")
	}
	if !strings.Contains(err.Error(), certPath) && !strings.Contains(err.Error(), keyPath) {
		t.Errorf("错误信息里应点出已存在的文件路径；实际: %v", err)
	}

	if got := readFile(t, certPath); !bytes.Equal(got, certBefore) {
		t.Error("重复 SaveNew 后原证书文件被改动了")
	}
	if got := readFile(t, keyPath); !bytes.Equal(got, keyBefore) {
		t.Error("重复 SaveNew 后原私钥文件被改动了")
	}
}

// TestSaveNewRejectsPartialTarget 证明"两个目标里只要有一个已存在就整体拒绝"，
// 不能出现"证书写了、私钥没写"的半套 CA。
func TestSaveNewRejectsPartialTarget(t *testing.T) {
	ca := testCA(t)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")
	writeTestFile(t, keyPath, "占位内容")

	if err := ca.SaveNew(certPath, keyPath); err == nil {
		t.Fatal("私钥路径已存在时必须整体拒绝")
	}
	if _, err := os.Stat(certPath); !os.IsNotExist(err) {
		t.Error("被拒绝时不应写出证书文件（半套 CA 比没有更难查）")
	}
	if got := readFile(t, keyPath); string(got) != "占位内容" {
		t.Error("被拒绝时不应改动已存在的文件")
	}
}

// TestSaveNewRejectsSamePath 证明证书与私钥不能共用一个文件：那会让 0644 的证书把私钥一起发出去。
func TestSaveNewRejectsSamePath(t *testing.T) {
	ca := testCA(t)
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := ca.SaveNew(path, path); err == nil {
		t.Fatal("证书与私钥同路径时必须报错")
	}
}

// TestLoadCAMismatch 是 LoadCA 最要紧的一条：证书与私钥不配对必须报错。
func TestLoadCAMismatch(t *testing.T) {
	ca1 := testCA(t)
	ca2 := testCA(t)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")
	// 故意混用：ca1 的证书配 ca2 的私钥。
	writeTestFile(t, certPath, string(ca1.CertPEM))
	writeTestFile(t, keyPath, string(ca2.KeyPEM))

	_, err := LoadCA(certPath, keyPath)
	if err == nil {
		t.Fatal("证书与私钥不匹配时必须报错（否则签出的叶子在节点侧全部验不过）")
	}
	if !strings.Contains(err.Error(), "does not match") {
		t.Errorf("错误信息应说明「不匹配」(does not match)；实际: %v", err)
	}
}

// TestLoadCARejectsNonCA 证明拿一张叶子证书当 CA 会被拦下。
func TestLoadCARejectsNonCA(t *testing.T) {
	certPEM, keyPEM := testSelfSignedNonCA(t)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "notca.crt")
	keyPath := filepath.Join(dir, "notca.key")
	writeTestFile(t, certPath, string(certPEM))
	writeTestFile(t, keyPath, string(keyPEM))

	if _, err := LoadCA(certPath, keyPath); err == nil {
		t.Fatal("非 CA 证书必须被拒绝")
	}
}

// TestLoadCAMissingFiles 覆盖"路径写错"这一最常见的排障入口。
func TestLoadCAMissingFiles(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")
	writeTestFile(t, certPath, "不是证书")

	if _, err := LoadCA(certPath, keyPath); err == nil {
		t.Fatal("私钥文件缺失时必须报错")
	}
	if _, err := LoadCA(filepath.Join(dir, "不存在.crt"), keyPath); err == nil {
		t.Fatal("证书文件缺失时必须报错")
	}
}

// TestIssueServer 证明服务端证书真的能被 VerifyHostname 通过（IP 与 DNS 两种形态都测）。
func TestIssueServer(t *testing.T) {
	ca := testCA(t)
	const validity = 90 * 24 * time.Hour
	hosts := []string{"192.0.2.10", "hub.example.com", " 192.0.2.11 "}

	certPEM, keyPEM, err := ca.IssueServer(hosts, validity)
	if err != nil {
		t.Fatalf("IssueServer 失败: %v", err)
	}
	cert := parseCert(t, certPEM)

	if err := cert.VerifyHostname("192.0.2.10"); err != nil {
		t.Errorf("节点连接的 IP 192.0.2.10 应当通过 VerifyHostname: %v", err)
	}
	if err := cert.VerifyHostname("hub.example.com"); err != nil {
		t.Errorf("DNS 名 hub.example.com 应当通过 VerifyHostname: %v", err)
	}
	if err := cert.VerifyHostname("192.0.2.11"); err != nil {
		t.Errorf("hosts 里带空白的项被 trim 后也应当有效: %v", err)
	}
	if err := cert.VerifyHostname("192.0.2.99"); err == nil {
		t.Error("不在 SAN 里的地址不应通过 VerifyHostname")
	}
	if !hasEKU(cert, x509.ExtKeyUsageServerAuth) {
		t.Error("服务端证书的 ExtKeyUsage 必须含 ServerAuth")
	}
	if err := cert.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("服务端证书应由本 CA 签发: %v", err)
	}
	if key, err := ParseKeyPEM(keyPEM); err != nil || key == nil {
		t.Errorf("服务端私钥 PEM 无法解析: %v", err)
	}
	// 有效期与契约一致：NotAfter 落在 now+validity 附近（留时钟偏移余量）。
	if d := time.Until(cert.NotAfter); d > validity || d < validity-time.Minute {
		t.Errorf("服务端证书剩余有效期 %v，期望约 %v", d, validity)
	}
}

// TestIssueServerRejectsBadHosts 覆盖 hosts 的四种非法输入。
func TestIssueServerRejectsBadHosts(t *testing.T) {
	ca := testCA(t)
	cases := []struct {
		name  string
		hosts []string
	}{
		{"nil", nil},
		{"空切片", []string{}},
		{"只有空白", []string{"", "   "}},
		{"带端口", []string{"192.0.2.10:27443"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ca.IssueServer(tc.hosts, DefaultLeafValidity); err == nil {
				t.Fatalf("hosts=%v 必须报错（空 SAN 的证书让 agent 无据可依）", tc.hosts)
			}
		})
	}
}

// TestIssueRejectsNonPositiveValidity 证明有效期不能"默认"——否则短周期试跑会静默变成 1 年。
func TestIssueRejectsNonPositiveValidity(t *testing.T) {
	ca := testCA(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	if _, _, err := ca.IssueServer([]string{"192.0.2.10"}, 0); err == nil {
		t.Error("IssueServer 的 validity=0 必须报错")
	}
	if _, err := ca.IssueClient(testMachineID, &key.PublicKey, -time.Hour); err == nil {
		t.Error("IssueClient 的负有效期必须报错")
	}
	if _, err := ca.IssueClientFromCSR([]byte("x"), 0); err == nil {
		t.Error("IssueClientFromCSR 的 validity=0 必须报错")
	}
}

// TestIssueClient 覆盖叶子证书的身份、用途与有效期。
func TestIssueClient(t *testing.T) {
	ca := testCA(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	const validity = 90 * 24 * time.Hour

	certPEM, err := ca.IssueClient("01234567-89AB-CDEF-0123-456789ABCDEF", &key.PublicKey, validity)
	if err != nil {
		t.Fatalf("IssueClient 失败: %v", err)
	}
	cert := parseCert(t, certPEM)

	got, err := MachineIDFromCert(cert)
	if err != nil {
		t.Fatalf("从签出的证书取 machine-id 失败: %v", err)
	}
	if got != testMachineID {
		t.Errorf("证书 SAN 里的 machine-id = %q，期望规范化后的 %q", got, testMachineID)
	}
	if !hasEKU(cert, x509.ExtKeyUsageClientAuth) {
		t.Error("客户端证书的 ExtKeyUsage 必须含 ClientAuth")
	}
	if err := cert.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("客户端证书应由本 CA 签发: %v", err)
	}
	if d := time.Until(cert.NotAfter); d > validity || d < validity-time.Minute {
		t.Errorf("客户端证书剩余有效期 %v，期望约 %v", d, validity)
	}
	// 叶子不能"能签发"：否则一台节点就能自己造出别的节点证书。
	if cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign != 0 {
		t.Error("客户端证书不能是 CA，也不能带 CertSign")
	}
}

// TestIssueClientRejects 覆盖 machine-id 非法与公钥缺失。
func TestIssueClientRejects(t *testing.T) {
	ca := testCA(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	if _, err := ca.IssueClient("gpu-b2", &key.PublicKey, DefaultLeafValidity); err == nil {
		t.Error("非法 machine-id 必须报错")
	}
	if _, err := ca.IssueClient(testMachineID, nil, DefaultLeafValidity); err == nil {
		t.Error("nil 公钥必须报错")
	}
	if _, err := ca.IssueClient(testMachineID, struct{}{}, DefaultLeafValidity); err == nil {
		t.Error("不支持的公钥类型必须报错")
	}
}

// TestIssueClientFromCSR 覆盖续期路径：CSR 里的 machine-id 被采用，
// 而 CSR 自带的其他字段（这里故意塞了 CN 与别的 URI）一律不进入签发的证书。
func TestIssueClientFromCSR(t *testing.T) {
	ca := testCA(t)
	_, csrPEM := testCSR(t, testMachineID)

	certPEM, err := ca.IssueClientFromCSR(csrPEM, DefaultLeafValidity)
	if err != nil {
		t.Fatalf("IssueClientFromCSR 失败: %v", err)
	}
	cert := parseCert(t, certPEM)

	got, err := MachineIDFromCert(cert)
	if err != nil {
		t.Fatalf("从签出的证书取 machine-id 失败: %v", err)
	}
	if got != testMachineID {
		t.Errorf("签出的 machine-id = %q，期望 %q", got, testMachineID)
	}
	if !hasEKU(cert, x509.ExtKeyUsageClientAuth) {
		t.Error("CSR 签发的证书 ExtKeyUsage 必须含 ClientAuth")
	}
	if err := cert.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("CSR 签发的证书应由本 CA 签发: %v", err)
	}
	// CSR 的 Subject 是 "nodeferry-agent"，但证书 CN 必须是 hub 认定的 machine-id，
	// 否则节点就能靠 CSR 自选身份。
	if cert.Subject.CommonName != testMachineID {
		t.Errorf("证书 CN = %q，期望 %q（CSR 的 Subject 不应被采用）", cert.Subject.CommonName, testMachineID)
	}
	if len(cert.DNSNames) != 0 || len(cert.IPAddresses) != 0 || len(cert.EmailAddresses) != 0 {
		t.Errorf("证书不应带上 CSR 里的非身份 SAN：DNS=%v IP=%v Email=%v", cert.DNSNames, cert.IPAddresses, cert.EmailAddresses)
	}
}

// TestIssueClientFromCSRRejects 是没有 machine-id 的 CSR 必须被拒绝的那条硬要求。
func TestIssueClientFromCSRRejects(t *testing.T) {
	ca := testCA(t)

	t.Run("CSR 没有 machine-id SAN", func(t *testing.T) {
		_, csrPEM := testCSR(t)
		_, err := ca.IssueClientFromCSR(csrPEM, DefaultLeafValidity)
		if err == nil {
			t.Fatal("没有身份 SAN 的 CSR 必须被拒绝（否则等于允许匿名续期）")
		}
		if !strings.Contains(err.Error(), "machine-id") {
			t.Errorf("错误信息应点明缺 machine-id；实际: %v", err)
		}
	})

	t.Run("不是 PEM", func(t *testing.T) {
		if _, err := ca.IssueClientFromCSR([]byte("这不是 CSR"), DefaultLeafValidity); err == nil {
			t.Fatal("非 PEM 输入必须报错")
		}
	})

	t.Run("块类型不对", func(t *testing.T) {
		wrong := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")})
		if _, err := ca.IssueClientFromCSR(wrong, DefaultLeafValidity); err == nil {
			t.Fatal("非 CSR 的 PEM 必须报错")
		}
	})
}

// TestIssueClientFromCSRRejectsTamperedCSR 证明自签名校验真的在跑：
// 把 CSR 的签名位翻一下，必须拒绝——否则任何人都能替别人的 machine-id 申请证书。
func TestIssueClientFromCSRRejectsTamperedCSR(t *testing.T) {
	ca := testCA(t)
	der, csrPEM := testCSRDER(t, testMachineID)
	if _, err := ca.IssueClientFromCSR(csrPEM, DefaultLeafValidity); err != nil {
		t.Fatalf("未篡改的 CSR 应当通过: %v", err)
	}

	block, _ := pem.Decode(csrPEM)
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatalf("解析 CSR 失败: %v", err)
	}
	// 篡改公钥对应的签名字节（改 SAN 而不重签，是最贴近真实攻击的做法）。
	tampered := append([]byte(nil), der...)
	tampered[len(tampered)-1] ^= 0xff
	tamperedPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: tampered})
	if _, err := ca.IssueClientFromCSR(tamperedPEM, DefaultLeafValidity); err == nil {
		t.Fatalf("签名被篡改的 CSR 必须被拒绝（原始 CSR: %v）", csr.Subject)
	}
}

// TestFingerprintMatchesNodefacts 是防漂移的交叉断言：
// identity.Fingerprint 必须与权威实现逐字节一致，否则 token 文件里的指纹
// 与注册表里的指纹会互相否认。
func TestFingerprintMatchesNodefacts(t *testing.T) {
	ca := testCA(t)
	certPEM := testClientCertPEM(t, ca, testMachineID)

	for _, pemBytes := range [][]byte{ca.CertPEM, certPEM} {
		got, err := Fingerprint(pemBytes)
		if err != nil {
			t.Fatalf("Fingerprint 失败: %v", err)
		}
		want, err := nodefacts.FingerprintFromCertPEM(pemBytes)
		if err != nil {
			t.Fatalf("权威实现 FingerprintFromCertPEM 失败: %v", err)
		}
		if got != want {
			t.Errorf("identity.Fingerprint = %q，nodefacts 权威实现 = %q：两处算法已经漂移", got, want)
		}
		if len(got) != 64 || got != strings.ToLower(got) {
			t.Errorf("指纹应是 64 位小写 hex，实际 %q", got)
		}
	}
}

// TestFingerprintDistinguishesCerts 证明指纹确实随证书变化（不是常量）。
func TestFingerprintDistinguishesCerts(t *testing.T) {
	ca := testCA(t)
	certA := testClientCertPEM(t, ca, testMachineID)
	certB := testClientCertPEM(t, ca, testMachineID2)

	fpA, err := Fingerprint(certA)
	if err != nil {
		t.Fatalf("计算指纹失败: %v", err)
	}
	fpB, err := Fingerprint(certB)
	if err != nil {
		t.Fatalf("计算指纹失败: %v", err)
	}
	if fpA == fpB {
		t.Error("两台不同节点的证书指纹不应相同")
	}
	if _, err := Fingerprint([]byte("不是证书")); err == nil {
		t.Error("非证书输入必须报错")
	}
}

// TestKeyPEMRoundTrip 覆盖私钥编码/解码，并接受 PKCS#8 形态。
func TestKeyPEMRoundTrip(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	keyPEM, err := EncodeKeyPEM(key)
	if err != nil {
		t.Fatalf("EncodeKeyPEM 失败: %v", err)
	}
	back, err := ParseKeyPEM(keyPEM)
	if err != nil {
		t.Fatalf("ParseKeyPEM 失败: %v", err)
	}
	if !key.Equal(back) {
		t.Error("私钥往返后不一致")
	}

	// PKCS#8 形态也必须能读：运维手工生成的多半是这种。
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("序列化 PKCS#8 失败: %v", err)
	}
	pkcs8PEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	if _, err := ParseKeyPEM(pkcs8PEM); err != nil {
		t.Errorf("PKCS#8 私钥应当能解析: %v", err)
	}

	if _, err := ParseKeyPEM(nil); err == nil {
		t.Error("空输入必须报错")
	}
	if _, err := ParseKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("x")})); err == nil {
		t.Error("非 ECDSA 私钥必须报错")
	}
	if _, err := EncodeKeyPEM(nil); err == nil {
		t.Error("nil 私钥必须报错")
	}
}

// testSelfSignedNonCA 造一对"自签但不是 CA"的证书/私钥，用来测 LoadCA 的拒绝分支。
func testSelfSignedNonCA(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "not-a-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  false,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("自签叶子证书失败: %v", err)
	}
	keyPEM, err = EncodeKeyPEM(key)
	if err != nil {
		t.Fatalf("编码私钥失败: %v", err)
	}
	return EncodeCertPEM(der), keyPEM
}

// testCSRDER 返回 CSR 的 DER 与 PEM 两种形态（篡改用例需要改 DER 字节）。
func testCSRDER(t *testing.T, machineID string) (der, csrPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成 CSR 私钥失败: %v", err)
	}
	uri, err := SANURI(machineID)
	if err != nil {
		t.Fatalf("构造 SAN URI 失败: %v", err)
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatalf("解析 SAN URI 失败: %v", err)
	}
	tmpl := &x509.CertificateRequest{Subject: pkix.Name{CommonName: "nodeferry-agent"}, URIs: []*url.URL{u}}
	der, err = x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatalf("生成 CSR 失败: %v", err)
	}
	return der, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// readFile 读文件并在失败时终止用例。
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", path, err)
	}
	return data
}
