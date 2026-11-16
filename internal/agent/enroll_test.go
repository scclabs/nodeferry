package agent

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// 本文件测 enroll.go 里那些**纯判断**的辅助函数：续期判据、本地身份可用性判断、
// 落盘权限、以及"入网响应该不该被相信"的两道校验。
//
// 端到端路径（真的走一遍 Enroll）在 agent_test.go；这里测的是边界与拒绝条件——
// 那些在端到端用例里很难精确构造的时刻（例如"正好用到 70%"）。

// TestRenewalDueBoundary 钉死契约 §2.3 的 70% 判据，尤其是边界。
//
// 用时长的整数比较（elapsed*10 > total*7）而不是浮点比例：边界上的浮点误差会让
// "该续期了"变成一次不确定的行为，而这类 bug 只会在某些证书上偶发。
func TestRenewalDueBoundary(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const total = 100 * time.Hour
	leaf := &x509.Certificate{NotBefore: base, NotAfter: base.Add(total)}

	cases := []struct {
		name string
		now  time.Time
		want bool
	}{
		{"刚签发", base, false},
		{"用掉 50%", base.Add(50 * time.Hour), false},
		{"用掉 69.9%", base.Add(69*time.Hour + 54*time.Minute), false},
		{"正好 70%", base.Add(70 * time.Hour), false}, // 边界取"严格大于"：正好 70% 时不续期
		{"用掉 70.1%", base.Add(70*time.Hour + 6*time.Minute), true},
		{"用掉 95%", base.Add(95 * time.Hour), true},
		{"已过期", base.Add(120 * time.Hour), true},
		{"时钟早于 NotBefore", base.Add(-time.Hour), false}, // 时间不对时不该乱续期
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := renewalDue(leaf, tc.now); got != tc.want {
				t.Fatalf("renewalDue(%s) = %v，期望 %v", tc.name, got, tc.want)
			}
		})
	}

	// 有效期非正的证书（NotBefore/NotAfter 反了或被改过）判成"该续期"：
	// 继续用一张看不懂的证书比去换一张新的更危险。
	broken := &x509.Certificate{NotBefore: base, NotAfter: base.Add(-time.Hour)}
	if !renewalDue(broken, base) {
		t.Fatal("有效期非正的证书应当触发续期")
	}
	if renewalDue(nil, base) {
		t.Fatal("没有证书时不该说该续期：那种情况走的是入网，不是续期")
	}
}

// TestInspectIdentity 覆盖"本地身份算不算可用"的四种情形。
//
// 判据刻意严格（证书与私钥都在、能解出 SAN、SAN 就是本机）：任何一条不满足都当作
// "没有身份"去走入网，而不是拿着半套或别人的身份硬连。
func TestInspectIdentity(t *testing.T) {
	ca, err := identity.NewCA("nodeferry-inspect-ca")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := rolecfg.Agent{
		PKI: rolecfg.AgentPKI{
			Cert: filepath.Join(dir, "agent.crt"),
			Key:  filepath.Join(dir, "agent.key"),
		},
	}

	t.Run("证书与私钥都不在", func(t *testing.T) {
		if got := inspectIdentity(cfg, testMachine); got.Enrolled {
			t.Fatal("文件都不在时不该判成已入网")
		}
	})

	t.Run("只有证书没有私钥", func(t *testing.T) {
		certPEM, keyPEM := makeLeaf(t, ca, testMachine, 0)
		if err := os.WriteFile(cfg.PKI.Cert, certPEM, 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(cfg.PKI.Cert)
		_ = keyPEM
		if got := inspectIdentity(cfg, testMachine); got.Enrolled {
			t.Fatal("只有证书没有私钥时不该判成已入网")
		}
	})

	t.Run("证书属于另一台机器", func(t *testing.T) {
		certPEM, keyPEM := makeLeaf(t, ca, "ffffffffffffffffffffffffffffffff", 0)
		if err := identity.SaveCertKey(cfg.PKI.Cert, cfg.PKI.Key, certPEM, keyPEM); err != nil {
			t.Fatal(err)
		}
		defer func() { os.Remove(cfg.PKI.Cert); os.Remove(cfg.PKI.Key) }()
		if got := inspectIdentity(cfg, testMachine); got.Enrolled {
			t.Fatal("证书身份不是本机时不该判成已入网：拿别人的身份连上去就是串台")
		}
	})

	t.Run("证书与私钥配套且身份是本机", func(t *testing.T) {
		certPEM, keyPEM := makeLeaf(t, ca, testMachine, 0)
		if err := identity.SaveCertKey(cfg.PKI.Cert, cfg.PKI.Key, certPEM, keyPEM); err != nil {
			t.Fatal(err)
		}
		defer func() { os.Remove(cfg.PKI.Cert); os.Remove(cfg.PKI.Key) }()
		got := inspectIdentity(cfg, testMachine)
		if !got.Enrolled {
			t.Fatal("配套且身份正确时应当判成已入网")
		}
		if got.Leaf == nil || string(got.CertPEM) != string(certPEM) {
			t.Fatal("判定结果里应当带上落盘的那张证书本身（后续要按它的 NotAfter 判续期）")
		}
	})
}

// TestSaveIdentityPermissions 验证凭据落盘的权限：私钥 0600、目录 0700。
//
// 为什么把它写成断言而不是"实现里写了就行"：私钥权限是节点上最常见的"能用但危险"，
// 它不会让任何功能失败，所以只有断言才能把它按住。
func TestSaveIdentityPermissions(t *testing.T) {
	ca, err := identity.NewCA("nodeferry-save-ca")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	cfg := rolecfg.Agent{
		PKI: rolecfg.AgentPKI{
			Cert: filepath.Join(root, "pki", "agent.crt"),
			Key:  filepath.Join(root, "pki", "agent.key"),
		},
		TrustAnchor: rolecfg.TrustAnchor{CACert: filepath.Join(root, "pki", "hub-ca.crt")},
	}
	certPEM, keyPEM := makeLeaf(t, ca, testMachine, 0)
	if err := saveIdentity(cfg, certPEM, keyPEM, ca.CertPEM); err != nil {
		t.Fatalf("saveIdentity 失败: %v", err)
	}

	keyInfo, err := os.Stat(cfg.PKI.Key)
	if err != nil {
		t.Fatal(err)
	}
	if perm := keyInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("私钥权限必须是 0600，实际 %#o", perm)
	}
	certInfo, err := os.Stat(cfg.PKI.Cert)
	if err != nil {
		t.Fatal(err)
	}
	// 证书本身是公开材料（要给 hub 看），0644 是对的；关键是它不能被别人改写。
	if perm := certInfo.Mode().Perm(); perm&0o022 != 0 {
		t.Fatalf("证书不该对同组/其他用户可写（实际 %#o）", perm)
	}
	caInfo, err := os.Stat(cfg.TrustAnchor.CACert)
	if err != nil {
		t.Fatal(err)
	}
	if perm := caInfo.Mode().Perm(); perm != 0o644 {
		t.Fatalf("信任锚应当是 0644（要能分发，但不能被任意用户改），实际 %#o", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(cfg.PKI.Key))
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("凭据目录权限必须是 0700，实际 %#o", perm)
	}
}

// TestWriteTrustAnchorReplacesAtomically 验证信任锚是"整份替换"而不是就地改写。
//
// 为什么在意：信任锚是一个被并发读的文件（拨号时读）。就地截断重写会让并发的读
// 看到空文件或半份内容——那正好落在"没有信任锚"的失败分支上，表现成随机的连接失败。
func TestWriteTrustAnchorReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub-ca.crt")
	first, err := identity.NewCA("nodeferry-anchor-1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := identity.NewCA("nodeferry-anchor-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeTrustAnchor(path, first.CertPEM); err != nil {
		t.Fatal(err)
	}
	if err := writeTrustAnchor(path, second.CertPEM); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(second.CertPEM) {
		t.Fatal("第二次写入应当整份替换成新 CA")
	}
	// 目录里不该留下临时文件。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "hub-ca.crt" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("临时文件应当被清掉，目录里实际有 %v", names)
	}
}

// TestVerifyAnchorRejectsMismatch 是"信任锚指纹不符就不落盘"的单元版本
// （端到端版本见 TestEnrollAlreadyEnrolledRejectsForeignCA）。
func TestVerifyAnchorRejectsMismatch(t *testing.T) {
	hubCA, err := identity.NewCA("nodeferry-verify-hub")
	if err != nil {
		t.Fatal(err)
	}
	otherCA, err := identity.NewCA("nodeferry-verify-other")
	if err != nil {
		t.Fatal(err)
	}
	wantFP, err := identity.Fingerprint(hubCA.CertPEM)
	if err != nil {
		t.Fatal(err)
	}

	if err := verifyAnchor(hubCA.CertPEM, wantFP); err != nil {
		t.Fatalf("指纹一致时应当通过: %v", err)
	}
	if err := verifyAnchor(otherCA.CertPEM, wantFP); err == nil {
		t.Fatal("指纹不一致时必须拒绝")
	} else if !strings.Contains(err.Error(), "refusing to write any credential") {
		t.Fatalf("错误里应当明确说拒绝落盘：%v", err)
	}
	if err := verifyAnchor(nil, wantFP); err == nil {
		t.Fatal("响应里没有 CA 时必须拒绝")
	}
}

// TestVerifyIssuedCertRejectsForeignIdentity 验证 hub 回一张"别人的证书"或
// "配不上这把私钥的证书"时必须拒绝落盘。
func TestVerifyIssuedCertRejectsForeignIdentity(t *testing.T) {
	ca, err := identity.NewCA("nodeferry-issued-ca")
	if err != nil {
		t.Fatal(err)
	}
	req, err := newCertificateRequest(testMachine)
	if err != nil {
		t.Fatal(err)
	}

	// 正常路径：照本机 CSR 签发的证书应当通过。
	good, err := ca.IssueClientFromCSR(req.CSRPEM, testLeafYear)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyIssuedCert(good, testMachine, req); err != nil {
		t.Fatalf("照本机 CSR 签发的证书应当通过: %v", err)
	}

	// 别人的身份：SAN 是另一台机器。
	foreign, err := ca.IssueClientFromCSR(mustCSR(t, "ffffffffffffffffffffffffffffffff").CSRPEM, testLeafYear)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyIssuedCert(foreign, testMachine, req); err == nil {
		t.Fatal("身份不是本机的证书必须被拒绝")
	} else if !strings.Contains(err.Error(), "refusing to write") {
		t.Fatalf("错误里应当说明拒绝落盘：%v", err)
	}

	// 公钥不是本次 CSR 那把：拿着它连不上 hub，必须在入网这一步就失败。
	otherReq, err := newCertificateRequest(testMachine)
	if err != nil {
		t.Fatal(err)
	}
	mismatched, err := ca.IssueClientFromCSR(otherReq.CSRPEM, testLeafYear)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyIssuedCert(mismatched, testMachine, req); err == nil {
		t.Fatal("公钥与本次 CSR 不一致的证书必须被拒绝")
	} else if !strings.Contains(err.Error(), "does not match this CSR") {
		t.Fatalf("错误里应当说明公钥对不上：%v", err)
	}
}

// TestNewCertificateRequestShape 验证 CSR 的两件关键属性：SAN 是本机 machine-id，
// 私钥是本次新生成的（因此入网不会复用任何已有私钥）。
func TestNewCertificateRequestShape(t *testing.T) {
	req, err := newCertificateRequest(testMachine)
	if err != nil {
		t.Fatalf("生成 CSR 失败: %v", err)
	}
	block, _ := pem.Decode(req.CSRPEM)
	if block == nil {
		t.Fatal("CSR 应当是 PEM 编码")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatalf("解析 CSR 失败: %v", err)
	}
	// 私钥必须是本次 CSR 里那把：hub 签出来的证书要配得上它。
	if pub, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&req.Key.PublicKey) {
		t.Fatal("CSR 里的公钥与本机私钥不配套")
	}
	wantSAN, err := identity.SANURI(testMachine)
	if err != nil {
		t.Fatal(err)
	}
	if len(csr.URIs) != 1 || csr.URIs[0].String() != wantSAN {
		t.Fatalf("CSR 的 SAN 应当是 %s，实际 %v", wantSAN, csr.URIs)
	}
	if req.Key == nil || req.Key.D == nil {
		t.Fatal("CSR 必须带一把新生成的私钥（入网后的证书要与它配套）")
	}
	// 两次生成的私钥必须不同：复用私钥会让"换了机器但身份没换"变得可能。
	other, err := newCertificateRequest(testMachine)
	if err != nil {
		t.Fatal(err)
	}
	if req.Key.D.Cmp(other.Key.D) == 0 {
		t.Fatal("每次入网都应当新生成私钥，实际两次是同一把")
	}
}

// mustCSR 造一个指定 machine-id 的 CSR（用于伪造"别人的证书"）。
func mustCSR(t *testing.T, machineID string) certificateRequest {
	t.Helper()
	req, err := newCertificateRequest(machineID)
	if err != nil {
		t.Fatalf("生成 CSR（%s）失败: %v", machineID, err)
	}
	return req
}
