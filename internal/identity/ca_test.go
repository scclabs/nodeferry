package identity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io/fs"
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
		t.Fatalf("generating test CA failed: %v", err)
	}
	return ca
}

// parseCert 是测试里解析证书的短手（生产代码用 ParseCertPEM）。
func parseCert(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	cert, err := ParseCertPEM(certPEM)
	if err != nil {
		t.Fatalf("parsing cert failed: %v", err)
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
		t.Error("CA cert IsCA must be true, otherwise issued leaves fail chain verification")
	}
	if ca.Cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Error("CA cert KeyUsage must include CertSign")
	}
	if ca.Cert.KeyUsage&x509.KeyUsageCRLSign == 0 {
		t.Error("CA cert KeyUsage must include CRLSign")
	}
	if !ca.Cert.BasicConstraintsValid {
		t.Error("CA cert must carry BasicConstraints (IsCA is only trusted when it is valid)")
	}
	if ca.Cert.Subject.CommonName != "nodeferry-test-ca" {
		t.Errorf("CA CommonName = %q, want nodeferry-test-ca", ca.Cert.Subject.CommonName)
	}
	// 自签：用自己的公钥验自己的签名。
	if err := ca.Cert.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("CA cert is not self-signed (self-verify failed): %v", err)
	}
	if ca.Cert.PublicKeyAlgorithm != x509.ECDSA || ca.Cert.PublicKey.(*ecdsa.PublicKey).Curve != elliptic.P256() {
		t.Errorf("CA must be ECDSA P-256, got %v", ca.Cert.PublicKeyAlgorithm)
	}

	// 有效期按契约是 10 年；用"签发时刻前后"夹住，避免依赖时间精度。
	// 证书里的时间是秒级精度（x509 编码如此），所以两侧各放宽 1 秒，避免秒以下截断造成的假失败。
	if ca.Cert.NotAfter.Before(before.Add(DefaultCAValidity).Add(-time.Second)) || ca.Cert.NotAfter.After(after.Add(DefaultCAValidity).Add(time.Second)) {
		t.Errorf("CA NotAfter = %v, want about %v (DefaultCAValidity=%v)",
			ca.Cert.NotAfter, before.Add(DefaultCAValidity), DefaultCAValidity)
	}
	// NotBefore 必须早于此刻：节点时钟略慢时，刚签发的证书不能因为"尚未生效"被拒。
	if !ca.Cert.NotBefore.Before(before) {
		t.Errorf("CA NotBefore = %v, should be before issue time %v (leave clock skew margin)", ca.Cert.NotBefore, before)
	}

	if len(ca.CertPEM) == 0 || len(ca.KeyPEM) == 0 {
		t.Error("CA must hold both certificate and key PEM")
	}
	// 私钥 PEM 必须能被自己解析回来（否则 SaveNew 落盘的就是废文件）。
	if _, err := ParseKeyPEM(ca.KeyPEM); err != nil {
		t.Errorf("CA KeyPEM cannot be parsed: %v", err)
	}
}

// TestNewCARejectsEmptyCommonName 证明空 CN 被拒绝：留空会导致事后无法辨认签发者。
func TestNewCARejectsEmptyCommonName(t *testing.T) {
	for _, cn := range []string{"", "   "} {
		if _, err := NewCA(cn); err == nil {
			t.Errorf("NewCA(%q) should error", cn)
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
		t.Fatalf("SaveNew failed: %v", err)
	}

	loaded, err := LoadCA(certPath, keyPath)
	if err != nil {
		t.Fatalf("LoadCA failed: %v", err)
	}
	if !bytes.Equal(loaded.CertPEM, ca.CertPEM) {
		t.Error("cert PEM bytes mismatch after round trip")
	}
	if loaded.Cert.Subject.CommonName != ca.Cert.Subject.CommonName {
		t.Errorf("CN mismatch after round trip: %q vs %q", loaded.Cert.Subject.CommonName, ca.Cert.Subject.CommonName)
	}
	// 私钥必须逐字节一致：比较 DER 而不是 PEM 文本，避免换行/头尾差异造成的假失败。
	origDER, err := x509.MarshalECPrivateKey(ca.Key)
	if err != nil {
		t.Fatalf("marshal original key failed: %v", err)
	}
	loadedDER, err := x509.MarshalECPrivateKey(loaded.Key)
	if err != nil {
		t.Fatalf("marshal loaded key failed: %v", err)
	}
	if !bytes.Equal(origDER, loadedDER) {
		t.Error("key mismatch after round trip")
	}

	if runtime.GOOS == "windows" {
		t.Log("unix permission bits are not checked on windows")
		return
	}
	assertPerm(t, dir, 0o700, "CA dir")
	assertPerm(t, certPath, 0o644, "CA cert")
	assertPerm(t, keyPath, 0o600, "CA key")
}

// assertPerm 断言路径的权限位恰好是 want。
//
// "恰好"是刻意的：0600 与 0640 在 ls 里都"只有自己可写"，但后者让同组用户能读走 CA 私钥。
func assertPerm(t *testing.T, path string, want os.FileMode, what string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s failed: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s (%s) has mode %#o, want %#o", what, path, got, want)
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
		t.Fatalf("first SaveNew failed: %v", err)
	}
	certBefore := readFile(t, certPath)
	keyBefore := readFile(t, keyPath)

	other := testCA(t)
	err := other.SaveNew(certPath, keyPath)
	if err == nil {
		t.Fatal("second SaveNew must fail (overwriting the CA would invalidate all issued certs)")
	}
	if !strings.Contains(err.Error(), certPath) && !strings.Contains(err.Error(), keyPath) {
		t.Errorf("error should name the existing file path; got: %v", err)
	}

	if got := readFile(t, certPath); !bytes.Equal(got, certBefore) {
		t.Error("original cert file was changed after duplicate SaveNew")
	}
	if got := readFile(t, keyPath); !bytes.Equal(got, keyBefore) {
		t.Error("original key file was changed after duplicate SaveNew")
	}
}

// TestSaveNewRejectsPartialTarget 证明"两个目标里只要有一个已存在就整体拒绝"，
// 不能出现"证书写了、私钥没写"的半套 CA。
func TestSaveNewRejectsPartialTarget(t *testing.T) {
	ca := testCA(t)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")
	writeTestFile(t, keyPath, "placeholder content")

	if err := ca.SaveNew(certPath, keyPath); err == nil {
		t.Fatal("reject entirely when the key path already exists")
	}
	if _, err := os.Stat(certPath); !os.IsNotExist(err) {
		t.Error("a rejected call must not write the cert file (a half CA is harder to debug than none)")
	}
	if got := readFile(t, keyPath); string(got) != "placeholder content" {
		t.Error("a rejected call must not modify existing files")
	}
}

// TestSaveNewRejectsSamePath 证明证书与私钥不能共用一个文件：那会让 0644 的证书把私钥一起发出去。
func TestSaveNewRejectsSamePath(t *testing.T) {
	ca := testCA(t)
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := ca.SaveNew(path, path); err == nil {
		t.Fatal("cert and key on the same path must error")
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
		t.Fatal("cert/key mismatch must error (otherwise issued leaves fail verification on nodes)")
	}
	if !strings.Contains(err.Error(), "does not match") {
		t.Errorf("error should say \"does not match\"; got: %v", err)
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
		t.Fatal("non-CA cert must be rejected")
	}
}

// TestLoadCAMissingFiles 覆盖"路径写错"这一最常见的排障入口。
func TestLoadCAMissingFiles(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")
	writeTestFile(t, certPath, "not a certificate")

	if _, err := LoadCA(certPath, keyPath); err == nil {
		t.Fatal("missing key file must error")
	}
	if _, err := LoadCA(filepath.Join(dir, "missing.crt"), keyPath); err == nil {
		t.Fatal("missing cert file must error")
	}
}

// TestIssueServer 证明服务端证书真的能被 VerifyHostname 通过（IP 与 DNS 两种形态都测）。
func TestIssueServer(t *testing.T) {
	ca := testCA(t)
	const validity = 90 * 24 * time.Hour
	hosts := []string{"192.0.2.10", "hub.example.com", " 192.0.2.11 "}

	certPEM, keyPEM, err := ca.IssueServer(hosts, validity)
	if err != nil {
		t.Fatalf("IssueServer failed: %v", err)
	}
	cert := parseCert(t, certPEM)

	if err := cert.VerifyHostname("192.0.2.10"); err != nil {
		t.Errorf("node-connected IP 192.0.2.10 should pass VerifyHostname: %v", err)
	}
	if err := cert.VerifyHostname("hub.example.com"); err != nil {
		t.Errorf("DNS name hub.example.com should pass VerifyHostname: %v", err)
	}
	if err := cert.VerifyHostname("192.0.2.11"); err != nil {
		t.Errorf("hosts entries with whitespace should be valid after trimming: %v", err)
	}
	if err := cert.VerifyHostname("192.0.2.99"); err == nil {
		t.Error("address not in SAN should not pass VerifyHostname")
	}
	if !hasEKU(cert, x509.ExtKeyUsageServerAuth) {
		t.Error("server cert ExtKeyUsage must include ServerAuth")
	}
	if err := cert.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("server cert should be signed by this CA: %v", err)
	}
	if key, err := ParseKeyPEM(keyPEM); err != nil || key == nil {
		t.Errorf("server key PEM cannot be parsed: %v", err)
	}
	// 有效期与契约一致：NotAfter 落在 now+validity 附近（留时钟偏移余量）。
	if d := time.Until(cert.NotAfter); d > validity || d < validity-time.Minute {
		t.Errorf("server cert remaining validity %v, want about %v", d, validity)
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
		{"empty slice", []string{}},
		{"whitespace only", []string{"", "   "}},
		{"with port", []string{"192.0.2.10:27443"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ca.IssueServer(tc.hosts, DefaultLeafValidity); err == nil {
				t.Fatalf("hosts=%v must error (a certificate with empty SAN leaves the agent with nothing to check)", tc.hosts)
			}
		})
	}
}

// TestIssueRejectsNonPositiveValidity 证明有效期不能"默认"——否则短周期试跑会静默变成 1 年。
func TestIssueRejectsNonPositiveValidity(t *testing.T) {
	ca := testCA(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating key failed: %v", err)
	}
	if _, _, err := ca.IssueServer([]string{"192.0.2.10"}, 0); err == nil {
		t.Error("IssueServer validity=0 must error")
	}
	if _, err := ca.IssueClient(testMachineID, &key.PublicKey, -time.Hour); err == nil {
		t.Error("IssueClient negative validity must error")
	}
	if _, err := ca.IssueClientFromCSR([]byte("x"), 0); err == nil {
		t.Error("IssueClientFromCSR validity=0 must error")
	}
}

// TestIssueClient 覆盖叶子证书的身份、用途与有效期。
func TestIssueClient(t *testing.T) {
	ca := testCA(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating key failed: %v", err)
	}
	const validity = 90 * 24 * time.Hour

	certPEM, err := ca.IssueClient("01234567-89AB-CDEF-0123-456789ABCDEF", &key.PublicKey, validity)
	if err != nil {
		t.Fatalf("IssueClient failed: %v", err)
	}
	cert := parseCert(t, certPEM)

	got, err := MachineIDFromCert(cert)
	if err != nil {
		t.Fatalf("failed to get machine-id from issued cert: %v", err)
	}
	if got != testMachineID {
		t.Errorf("machine-id in cert SAN = %q, want normalized %q", got, testMachineID)
	}
	if !hasEKU(cert, x509.ExtKeyUsageClientAuth) {
		t.Error("client cert ExtKeyUsage must include ClientAuth")
	}
	if err := cert.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("client cert should be signed by this CA: %v", err)
	}
	if d := time.Until(cert.NotAfter); d > validity || d < validity-time.Minute {
		t.Errorf("client cert remaining validity %v, want about %v", d, validity)
	}
	// 叶子不能"能签发"：否则一台节点就能自己造出别的节点证书。
	if cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign != 0 {
		t.Error("client cert must not be a CA or carry CertSign")
	}
}

// TestIssueClientRejects 覆盖 machine-id 非法与公钥缺失。
func TestIssueClientRejects(t *testing.T) {
	ca := testCA(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating key failed: %v", err)
	}
	if _, err := ca.IssueClient("gpu-b2", &key.PublicKey, DefaultLeafValidity); err == nil {
		t.Error("invalid machine-id must error")
	}
	if _, err := ca.IssueClient(testMachineID, nil, DefaultLeafValidity); err == nil {
		t.Error("nil public key must error")
	}
	if _, err := ca.IssueClient(testMachineID, struct{}{}, DefaultLeafValidity); err == nil {
		t.Error("unsupported public key type must error")
	}
}

// TestIssueClientFromCSR 覆盖续期路径：CSR 里的 machine-id 被采用，
// 而 CSR 自带的其他字段（这里故意塞了 CN 与别的 URI）一律不进入签发的证书。
func TestIssueClientFromCSR(t *testing.T) {
	ca := testCA(t)
	_, csrPEM := testCSR(t, testMachineID)

	certPEM, err := ca.IssueClientFromCSR(csrPEM, DefaultLeafValidity)
	if err != nil {
		t.Fatalf("IssueClientFromCSR failed: %v", err)
	}
	cert := parseCert(t, certPEM)

	got, err := MachineIDFromCert(cert)
	if err != nil {
		t.Fatalf("failed to get machine-id from issued cert: %v", err)
	}
	if got != testMachineID {
		t.Errorf("issued machine-id = %q, want %q", got, testMachineID)
	}
	if !hasEKU(cert, x509.ExtKeyUsageClientAuth) {
		t.Error("CSR-issued cert ExtKeyUsage must include ClientAuth")
	}
	if err := cert.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("CSR-issued cert should be signed by this CA: %v", err)
	}
	// CSR 的 Subject 是 "nodeferry-agent"，但证书 CN 必须是 hub 认定的 machine-id，
	// 否则节点就能靠 CSR 自选身份。
	if cert.Subject.CommonName != testMachineID {
		t.Errorf("cert CN = %q, want %q (CSR Subject must not be used)", cert.Subject.CommonName, testMachineID)
	}
	if len(cert.DNSNames) != 0 || len(cert.IPAddresses) != 0 || len(cert.EmailAddresses) != 0 {
		t.Errorf("cert must not carry non-identity SANs from the CSR: DNS=%v IP=%v Email=%v", cert.DNSNames, cert.IPAddresses, cert.EmailAddresses)
	}
}

// TestIssueClientFromCSRRejects 是没有 machine-id 的 CSR 必须被拒绝的那条硬要求。
func TestIssueClientFromCSRRejects(t *testing.T) {
	ca := testCA(t)

	t.Run("CSR has no machine-id SAN", func(t *testing.T) {
		_, csrPEM := testCSR(t)
		_, err := ca.IssueClientFromCSR(csrPEM, DefaultLeafValidity)
		if err == nil {
			t.Fatal("CSR without identity SAN must be rejected (otherwise anonymous renewal is allowed)")
		}
		if !strings.Contains(err.Error(), "machine-id") {
			t.Errorf("error should name the missing machine-id; got: %v", err)
		}
	})

	t.Run("not PEM", func(t *testing.T) {
		if _, err := ca.IssueClientFromCSR([]byte("this is not a CSR"), DefaultLeafValidity); err == nil {
			t.Fatal("non-PEM input must error")
		}
	})

	t.Run("wrong block type", func(t *testing.T) {
		wrong := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")})
		if _, err := ca.IssueClientFromCSR(wrong, DefaultLeafValidity); err == nil {
			t.Fatal("non-CSR PEM must error")
		}
	})
}

// TestIssueClientFromCSRRejectsTamperedCSR 证明自签名校验真的在跑：
// 把 CSR 的签名位翻一下，必须拒绝——否则任何人都能替别人的 machine-id 申请证书。
func TestIssueClientFromCSRRejectsTamperedCSR(t *testing.T) {
	ca := testCA(t)
	der, csrPEM := testCSRDER(t, testMachineID)
	if _, err := ca.IssueClientFromCSR(csrPEM, DefaultLeafValidity); err != nil {
		t.Fatalf("untampered CSR should pass: %v", err)
	}

	block, _ := pem.Decode(csrPEM)
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatalf("parsing CSR failed: %v", err)
	}
	// 篡改公钥对应的签名字节（改 SAN 而不重签，是最贴近真实攻击的做法）。
	tampered := append([]byte(nil), der...)
	tampered[len(tampered)-1] ^= 0xff
	tamperedPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: tampered})
	if _, err := ca.IssueClientFromCSR(tamperedPEM, DefaultLeafValidity); err == nil {
		t.Fatalf("CSR with tampered signature must be rejected (original CSR: %v)", csr.Subject)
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
			t.Fatalf("Fingerprint failed: %v", err)
		}
		want, err := nodefacts.FingerprintFromCertPEM(pemBytes)
		if err != nil {
			t.Fatalf("reference FingerprintFromCertPEM failed: %v", err)
		}
		if got != want {
			t.Errorf("identity.Fingerprint = %q, nodefacts reference = %q: the two algorithms have drifted", got, want)
		}
		if len(got) != 64 || got != strings.ToLower(got) {
			t.Errorf("fingerprint should be 64 lowercase hex chars, got %q", got)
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
		t.Fatalf("computing fingerprint failed: %v", err)
	}
	fpB, err := Fingerprint(certB)
	if err != nil {
		t.Fatalf("computing fingerprint failed: %v", err)
	}
	if fpA == fpB {
		t.Error("certificate fingerprints of two different nodes should differ")
	}
	if _, err := Fingerprint([]byte("not a certificate")); err == nil {
		t.Error("non-certificate input must error")
	}
}

// TestKeyPEMRoundTrip 覆盖私钥编码/解码，并接受 PKCS#8 形态。
func TestKeyPEMRoundTrip(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating key failed: %v", err)
	}
	keyPEM, err := EncodeKeyPEM(key)
	if err != nil {
		t.Fatalf("EncodeKeyPEM failed: %v", err)
	}
	back, err := ParseKeyPEM(keyPEM)
	if err != nil {
		t.Fatalf("ParseKeyPEM failed: %v", err)
	}
	if !key.Equal(back) {
		t.Error("private key mismatch after round trip")
	}

	// PKCS#8 形态也必须能读：运维手工生成的多半是这种。
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal PKCS#8 failed: %v", err)
	}
	pkcs8PEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	if _, err := ParseKeyPEM(pkcs8PEM); err != nil {
		t.Errorf("PKCS#8 key should parse: %v", err)
	}

	if _, err := ParseKeyPEM(nil); err == nil {
		t.Error("empty input must error")
	}
	if _, err := ParseKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("x")})); err == nil {
		t.Error("non-ECDSA key must error")
	}
	if _, err := EncodeKeyPEM(nil); err == nil {
		t.Error("nil private key must error")
	}
}

// testSelfSignedNonCA 造一对"自签但不是 CA"的证书/私钥，用来测 LoadCA 的拒绝分支。
func testSelfSignedNonCA(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating key failed: %v", err)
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
		t.Fatalf("self-signing leaf cert failed: %v", err)
	}
	keyPEM, err = EncodeKeyPEM(key)
	if err != nil {
		t.Fatalf("encoding key failed: %v", err)
	}
	return EncodeCertPEM(der), keyPEM
}

// testCSRDER 返回 CSR 的 DER 与 PEM 两种形态（篡改用例需要改 DER 字节）。
func testCSRDER(t *testing.T, machineID string) (der, csrPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating CSR key failed: %v", err)
	}
	uri, err := SANURI(machineID)
	if err != nil {
		t.Fatalf("failed to build SAN URI: %v", err)
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatalf("parsing SAN URI failed: %v", err)
	}
	tmpl := &x509.CertificateRequest{Subject: pkix.Name{CommonName: "nodeferry-agent"}, URIs: []*url.URL{u}}
	der, err = x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatalf("generating CSR failed: %v", err)
	}
	return der, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// readFile 读文件并在失败时终止用例。
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s failed: %v", path, err)
	}
	return data
}

func TestExpiryWarnings(t *testing.T) {
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	cert := func(role string, left time.Duration) NamedCert {
		return NamedCert{Role: role, Path: role, Cert: &x509.Certificate{NotAfter: now.Add(left)}}
	}
	cases := []struct {
		name  string
		certs []NamedCert
		want  string // "role:level"，逗号分隔，顺序与输入一致
	}{
		{"server expired", []NamedCert{cert("server", -time.Hour)}, "server:error"},
		{"server 29 days left", []NamedCert{cert("server", 29*day)}, "server:warn"},
		{"server 31 days left", []NamedCert{cert("server", 31*day)}, ""},
		{"CA 179 days left", []NamedCert{cert("ca", 179*day)}, "ca:warn"},
		{"CA 181 days left", []NamedCert{cert("ca", 181*day)}, ""},
		{"mixed", []NamedCert{
			cert("ca", 3650*day), cert("server", 10*day),
			cert("ca", 100*day), cert("server", -day),
		}, "server:warn,ca:warn,server:error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, w := range ExpiryWarnings(now, tc.certs) {
				level := "warn"
				if w.Expired {
					level = "error"
				}
				got = append(got, w.Role+":"+level)
			}
			if strings.Join(got, ",") != tc.want {
				t.Fatalf("got %v, want %q", got, tc.want)
			}
		})
	}
}

// newHubSet 用 InitHubCA（hub init 的同一条路径）在临时目录造一套四件套。
func newHubSet(t *testing.T, hosts ...string) CAFiles {
	t.Helper()
	dir := t.TempDir()
	files := CAFiles{
		CACert:     filepath.Join(dir, "ca.crt"),
		CAKey:      filepath.Join(dir, "ca.key"),
		ServerCert: filepath.Join(dir, "server.crt"),
		ServerKey:  filepath.Join(dir, "server.key"),
	}
	if _, err := InitHubCA(files, "nodeferry-test-ca", hosts); err != nil {
		t.Fatalf("InitHubCA failed: %v", err)
	}
	return files
}

// sanOf 把证书的 SAN 拍平成可比较的字符串（IP 在前，DNS 在后）。
func sanOf(cert *x509.Certificate) string {
	var parts []string
	for _, ip := range cert.IPAddresses {
		parts = append(parts, ip.String())
	}
	return strings.Join(append(parts, cert.DNSNames...), ",")
}

// TestRenewServerCert 盯住续期的全部契约：SAN 继承、新序列号与新私钥、由同一 CA 签发、
// 有效期与权限与首签一致，并且 CA 文件一字节都不动（agent 的信任锚就是 CA）。
func TestRenewServerCert(t *testing.T) {
	files := newHubSet(t, "192.0.2.10", "hub.example.internal")
	caCertBefore := readFile(t, files.CACert)
	caKeyBefore := readFile(t, files.CAKey)
	oldCert := parseCert(t, readFile(t, files.ServerCert))

	before := time.Now()
	leaf, err := RenewServerCert(files)
	after := time.Now()
	if err != nil {
		t.Fatalf("RenewServerCert failed: %v", err)
	}

	newCert := parseCert(t, readFile(t, files.ServerCert))
	if sanOf(newCert) != sanOf(oldCert) || sanOf(newCert) != "192.0.2.10,hub.example.internal" {
		t.Fatalf("SAN must be inherited from the existing certificate: got %q, want %q", sanOf(newCert), sanOf(oldCert))
	}
	if newCert.SerialNumber.Cmp(oldCert.SerialNumber) == 0 {
		t.Fatal("renewed certificate must carry a new serial number")
	}
	if newCert.SerialNumber.Cmp(leaf.SerialNumber) != 0 {
		t.Fatalf("returned leaf serial %v differs from the file on disk %v", leaf.SerialNumber, newCert.SerialNumber)
	}
	if newCert.NotAfter.Before(oldCert.NotAfter) {
		t.Fatalf("renewed NotAfter %v must not be earlier than the old %v", newCert.NotAfter, oldCert.NotAfter)
	}
	// 有效期 = DefaultLeafValidity（从签发时刻起算；x509 精度到秒，故用截断后的边界）。
	if newCert.NotAfter.Before(before.Add(DefaultLeafValidity).Truncate(time.Second)) ||
		newCert.NotAfter.After(after.Add(DefaultLeafValidity)) {
		t.Fatalf("renewed NotAfter %v is outside the issuing window (%v .. %v + validity)", newCert.NotAfter, before, after)
	}

	oldPub, _ := x509.MarshalPKIXPublicKey(oldCert.PublicKey)
	newPub, _ := x509.MarshalPKIXPublicKey(newCert.PublicKey)
	if bytes.Equal(oldPub, newPub) {
		t.Fatal("renewal must generate a new server key, not reuse the old public key")
	}
	key, err := ParseKeyPEM(readFile(t, files.ServerKey))
	if err != nil {
		t.Fatalf("parsing renewed key failed: %v", err)
	}
	keyPub, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if !bytes.Equal(keyPub, newPub) {
		t.Fatal("renewed private key does not match the renewed certificate")
	}

	ca, err := LoadCA(files.CACert, files.CAKey)
	if err != nil {
		t.Fatalf("loading CA failed: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	for _, host := range []string{"192.0.2.10", "hub.example.internal"} {
		if _, err := newCert.Verify(x509.VerifyOptions{Roots: pool, DNSName: host, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
			t.Fatalf("renewed certificate must verify for %s against the same CA: %v", host, err)
		}
	}

	for path, want := range map[string]fs.FileMode{files.ServerCert: 0o644, files.ServerKey: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Fatalf("%s mode = %v, want %v", path, info.Mode().Perm(), want)
		}
	}
	if !bytes.Equal(caCertBefore, readFile(t, files.CACert)) || !bytes.Equal(caKeyBefore, readFile(t, files.CAKey)) {
		t.Fatal("renewal must not touch the CA files: agents pin the CA, so changing it would cut off every node")
	}
}

// TestRenewServerCertKeepsOldFilesOnFailure 坏的 CA 私钥让续期在签发前就失败：
// 磁盘上的旧服务端证书与旧私钥字节不变，且没有残留的临时文件。
func TestRenewServerCertKeepsOldFilesOnFailure(t *testing.T) {
	files := newHubSet(t, "192.0.2.10")
	oldCert := readFile(t, files.ServerCert)
	oldKey := readFile(t, files.ServerKey)
	if err := os.WriteFile(files.CAKey, []byte("not a private key"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := RenewServerCert(files); err == nil {
		t.Fatal("renewal with a corrupt CA private key must fail")
	}
	if !bytes.Equal(oldCert, readFile(t, files.ServerCert)) || !bytes.Equal(oldKey, readFile(t, files.ServerKey)) {
		t.Fatal("a failed renewal must leave the existing server certificate and key untouched")
	}
	entries, err := os.ReadDir(filepath.Dir(files.ServerCert))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("a failed renewal must not leave temp files behind, found %v", names)
	}
}

// TestRenewServerCertAllowsExtraSANs 追加的新名字进入 SAN，旧名字保留，重复的不写两遍。
func TestRenewServerCertAllowsExtraSANs(t *testing.T) {
	files := newHubSet(t, "192.0.2.10")
	if _, err := RenewServerCert(files, "192.0.2.20", "192.0.2.10", "hub.example.internal"); err != nil {
		t.Fatalf("RenewServerCert with extra SANs failed: %v", err)
	}
	cert := parseCert(t, readFile(t, files.ServerCert))
	if got := sanOf(cert); got != "192.0.2.10,192.0.2.20,hub.example.internal" {
		t.Fatalf("SAN = %q, want the old address kept, the new ones added, no duplicates", got)
	}
}
