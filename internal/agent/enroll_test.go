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
		{"just issued", base, false},
		{"50% used", base.Add(50 * time.Hour), false},
		{"69.9% used", base.Add(69*time.Hour + 54*time.Minute), false},
		{"exactly 70%", base.Add(70 * time.Hour), false}, // boundary is "strictly greater than": no renewal at exactly 70%
		{"70.1% used", base.Add(70*time.Hour + 6*time.Minute), true},
		{"95% used", base.Add(95 * time.Hour), true},
		{"expired", base.Add(120 * time.Hour), true},
		{"clock before NotBefore", base.Add(-time.Hour), false}, // do not renew on a wrong clock
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := renewalDue(leaf, tc.now); got != tc.want {
				t.Fatalf("renewalDue(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	// 有效期非正的证书（NotBefore/NotAfter 反了或被改过）判成"该续期"：
	// 继续用一张看不懂的证书比去换一张新的更危险。
	broken := &x509.Certificate{NotBefore: base, NotAfter: base.Add(-time.Hour)}
	if !renewalDue(broken, base) {
		t.Fatal("a certificate with non-positive validity should trigger renewal")
	}
	if renewalDue(nil, base) {
		t.Fatal("no certificate should not mean renewal: that case goes through enrollment, not renewal")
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

	t.Run("neither certificate nor key present", func(t *testing.T) {
		if got := inspectIdentity(cfg, testMachine); got.Enrolled {
			t.Fatal("must not be judged enrolled when no files exist")
		}
	})

	t.Run("certificate without private key", func(t *testing.T) {
		certPEM, keyPEM := makeLeaf(t, ca, testMachine, 0)
		if err := os.WriteFile(cfg.PKI.Cert, certPEM, 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(cfg.PKI.Cert)
		_ = keyPEM
		if got := inspectIdentity(cfg, testMachine); got.Enrolled {
			t.Fatal("must not be judged enrolled with a certificate but no private key")
		}
	})

	t.Run("certificate belongs to another machine", func(t *testing.T) {
		certPEM, keyPEM := makeLeaf(t, ca, "ffffffffffffffffffffffffffffffff", 0)
		if err := identity.SaveCertKey(cfg.PKI.Cert, cfg.PKI.Key, certPEM, keyPEM); err != nil {
			t.Fatal(err)
		}
		defer func() { os.Remove(cfg.PKI.Cert); os.Remove(cfg.PKI.Key) }()
		if got := inspectIdentity(cfg, testMachine); got.Enrolled {
			t.Fatal("must not be judged enrolled when the certificate identity is not this machine: connecting with another identity crosses wires")
		}
	})

	t.Run("certificate and key match and identity is this machine", func(t *testing.T) {
		certPEM, keyPEM := makeLeaf(t, ca, testMachine, 0)
		if err := identity.SaveCertKey(cfg.PKI.Cert, cfg.PKI.Key, certPEM, keyPEM); err != nil {
			t.Fatal(err)
		}
		defer func() { os.Remove(cfg.PKI.Cert); os.Remove(cfg.PKI.Key) }()
		got := inspectIdentity(cfg, testMachine)
		if !got.Enrolled {
			t.Fatal("must be judged enrolled when the pair matches and the identity is correct")
		}
		if got.Leaf == nil || string(got.CertPEM) != string(certPEM) {
			t.Fatal("the result should include the persisted certificate itself (renewal later checks its NotAfter)")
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
		t.Fatalf("saveIdentity failed: %v", err)
	}

	keyInfo, err := os.Stat(cfg.PKI.Key)
	if err != nil {
		t.Fatal(err)
	}
	if perm := keyInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("private key permissions must be 0600, got %#o", perm)
	}
	certInfo, err := os.Stat(cfg.PKI.Cert)
	if err != nil {
		t.Fatal(err)
	}
	// 证书本身是公开材料（要给 hub 看），0644 是对的；关键是它不能被别人改写。
	if perm := certInfo.Mode().Perm(); perm&0o022 != 0 {
		t.Fatalf("certificate must not be writable by group/others (got %#o)", perm)
	}
	caInfo, err := os.Stat(cfg.TrustAnchor.CACert)
	if err != nil {
		t.Fatal(err)
	}
	if perm := caInfo.Mode().Perm(); perm != 0o644 {
		t.Fatalf("trust anchor should be 0644 (distributable, but not writable by arbitrary users), got %#o", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(cfg.PKI.Key))
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("credentials directory permissions must be 0700, got %#o", perm)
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
		t.Fatal("the second write should replace the whole CA with the new one")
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
		t.Fatalf("temporary files should be removed, directory still has %v", names)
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
		t.Fatalf("should pass when the fingerprint matches: %v", err)
	}
	if err := verifyAnchor(otherCA.CertPEM, wantFP); err == nil {
		t.Fatal("must reject when the fingerprint does not match")
	} else if !strings.Contains(err.Error(), "refusing to write any credential") {
		t.Fatalf("error should clearly say the credentials were rejected and not persisted: %v", err)
	}
	if err := verifyAnchor(nil, wantFP); err == nil {
		t.Fatal("must reject when the response has no CA")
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
		t.Fatalf("a certificate issued from this machine's CSR should pass: %v", err)
	}

	// 别人的身份：SAN 是另一台机器。
	foreign, err := ca.IssueClientFromCSR(mustCSR(t, "ffffffffffffffffffffffffffffffff").CSRPEM, testLeafYear)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyIssuedCert(foreign, testMachine, req); err == nil {
		t.Fatal("a certificate whose identity is not this machine must be rejected")
	} else if !strings.Contains(err.Error(), "refusing to write") {
		t.Fatalf("error should say the credentials were rejected and not persisted: %v", err)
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
		t.Fatal("a certificate whose public key does not match this CSR must be rejected")
	} else if !strings.Contains(err.Error(), "does not match this CSR") {
		t.Fatalf("error should say the public key does not match: %v", err)
	}
}

// TestNewCertificateRequestShape 验证 CSR 的两件关键属性：SAN 是本机 machine-id，
// 私钥是本次新生成的（因此入网不会复用任何已有私钥）。
func TestNewCertificateRequestShape(t *testing.T) {
	req, err := newCertificateRequest(testMachine)
	if err != nil {
		t.Fatalf("generate CSR: %v", err)
	}
	block, _ := pem.Decode(req.CSRPEM)
	if block == nil {
		t.Fatal("CSR should be PEM encoded")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatalf("parse CSR: %v", err)
	}
	// 私钥必须是本次 CSR 里那把：hub 签出来的证书要配得上它。
	if pub, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&req.Key.PublicKey) {
		t.Fatal("the public key in the CSR does not match the local private key")
	}
	wantSAN, err := identity.SANURI(testMachine)
	if err != nil {
		t.Fatal(err)
	}
	if len(csr.URIs) != 1 || csr.URIs[0].String() != wantSAN {
		t.Fatalf("CSR SAN should be %s, got %v", wantSAN, csr.URIs)
	}
	if req.Key == nil || req.Key.D == nil {
		t.Fatal("the CSR must carry a newly generated private key (the issued certificate must match it)")
	}
	// 两次生成的私钥必须不同：复用私钥会让"换了机器但身份没换"变得可能。
	other, err := newCertificateRequest(testMachine)
	if err != nil {
		t.Fatal(err)
	}
	if req.Key.D.Cmp(other.Key.D) == 0 {
		t.Fatal("each enrollment should generate a new private key, but two runs used the same one")
	}
}

// mustCSR 造一个指定 machine-id 的 CSR（用于伪造"别人的证书"）。
func mustCSR(t *testing.T, machineID string) certificateRequest {
	t.Helper()
	req, err := newCertificateRequest(machineID)
	if err != nil {
		t.Fatalf("generate CSR (%s): %v", machineID, err)
	}
	return req
}

// TestInspectIdentityRejectsMismatchedPair 证书与私钥来自两把不同的密钥：两个文件都在、
// 都能读、SAN 也是本机，但 TLS 握手必然失败。这种状态必须判为"未入网"，走重新入网。
func TestInspectIdentityRejectsMismatchedPair(t *testing.T) {
	ca, err := identity.NewCA("nodeferry-mismatch-ca")
	if err != nil {
		t.Fatal(err)
	}
	cfg := rolecfg.Agent{PKI: rolecfg.AgentPKI{
		Cert: filepath.Join(t.TempDir(), "agent.crt"),
		Key:  filepath.Join(t.TempDir(), "agent.key"),
	}}
	certPEM, _ := makeLeaf(t, ca, testMachine, 0)
	_, otherKeyPEM := makeLeaf(t, ca, testMachine, 0) // 另一把私钥
	if err := identity.SaveCertKey(cfg.PKI.Cert, cfg.PKI.Key, certPEM, otherKeyPEM); err != nil {
		t.Fatal(err)
	}
	if got := inspectIdentity(cfg, testMachine); got.Enrolled {
		t.Fatal("a certificate whose private key does not pair with it must not be judged enrolled: mTLS would fail on every dial and the agent would never recover")
	}
}

// TestInspectIdentityRejectsExpiredCertificate 证书已过 NotAfter：握手一定失败，
// 而续期又需要先有 mTLS，因此必须判为未入网，由入网流程换一张新证书。
func TestInspectIdentityRejectsExpiredCertificate(t *testing.T) {
	ca, err := identity.NewCA("nodeferry-expired-ca")
	if err != nil {
		t.Fatal(err)
	}
	cfg := rolecfg.Agent{PKI: rolecfg.AgentPKI{
		Cert: filepath.Join(t.TempDir(), "agent.crt"),
		Key:  filepath.Join(t.TempDir(), "agent.key"),
	}}
	certPEM, keyPEM := makeLeaf(t, ca, testMachine, 1.5) // 已用掉 150%：NotAfter 在过去
	if err := identity.SaveCertKey(cfg.PKI.Cert, cfg.PKI.Key, certPEM, keyPEM); err != nil {
		t.Fatal(err)
	}
	if got := inspectIdentity(cfg, testMachine); got.Enrolled {
		t.Fatal("an expired certificate must not be judged enrolled: the hub rejects it at the TLS layer and renewal cannot run without mTLS")
	}
}

// TestReplaceCertKeySecondStepFailureLeavesDetectableState 验证 replaceCertKey 的崩溃窗口：
// 第一步（证书）成功、第二步（私钥）失败后，磁盘上是"新证书 + 旧私钥"，
// 且下一次 inspectIdentity 必须能识别出这是坏状态（否则窗口会变成永久故障）。
//
// 第二步的失败用只读目录制造（私钥与证书放在不同目录）。root 不受目录权限约束，故跳过。
func TestReplaceCertKeySecondStepFailureLeavesDetectableState(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: directory permissions do not block writes, so the second step cannot be made to fail")
	}
	ca, err := identity.NewCA("nodeferry-replace-ca")
	if err != nil {
		t.Fatal(err)
	}
	certDir, keyDir := t.TempDir(), t.TempDir()
	cfg := rolecfg.Agent{PKI: rolecfg.AgentPKI{
		Cert: filepath.Join(certDir, "agent.crt"),
		Key:  filepath.Join(keyDir, "agent.key"),
	}}
	oldCertPEM, oldKeyPEM := makeLeaf(t, ca, testMachine, 0)
	if err := identity.SaveCertKey(cfg.PKI.Cert, cfg.PKI.Key, oldCertPEM, oldKeyPEM); err != nil {
		t.Fatal(err)
	}
	newCertPEM, newKeyPEM := makeLeaf(t, ca, testMachine, 0)

	if err := os.Chmod(keyDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(keyDir, 0o700) })
	if err := replaceCertKey(cfg.PKI.Cert, cfg.PKI.Key, newCertPEM, newKeyPEM); err == nil {
		t.Fatal("replaceCertKey must fail when the private key cannot be written")
	}

	gotCert, err := os.ReadFile(cfg.PKI.Cert)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotCert) != string(newCertPEM) {
		t.Fatal("after the first step the certificate on disk should already be the new one (the comment documents this window)")
	}
	gotKey, err := os.ReadFile(cfg.PKI.Key)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotKey) != string(oldKeyPEM) {
		t.Fatal("the private key on disk should still be the old one after the second step failed")
	}
	if got := inspectIdentity(cfg, testMachine); got.Enrolled {
		t.Fatal("a new certificate with the old private key must be detected as unusable on the next start, not judged enrolled")
	}
}

// TestSelfHealStaleIdentityReenrolls 端到端：磁盘上是坏凭据（配对不上 / 已过期），
// 启动后应当走一次入网、换上一套能用的凭据，并且之后判为已入网。
func TestSelfHealStaleIdentityReenrolls(t *testing.T) {
	cases := []struct {
		name  string
		stage func(t *testing.T, env *testEnv)
	}{
		{"mismatched pair", func(t *testing.T, env *testEnv) {
			certPEM, _ := makeLeaf(t, env.hub.ca, testMachine, 0)
			_, otherKeyPEM := makeLeaf(t, env.hub.ca, testMachine, 0)
			pki := filepath.Join(env.root, "pki")
			if err := identity.SaveCertKey(filepath.Join(pki, "agent.crt"), filepath.Join(pki, "agent.key"), certPEM, otherKeyPEM); err != nil {
				t.Fatal(err)
			}
		}},
		{"expired certificate", func(t *testing.T, env *testEnv) {
			env.writeEnrolledCert(t, 1.5)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, nil)
			env.writeTokenFile(t, env.hub.ca.CertPEM, "", "")
			tc.stage(t, env)

			opts := env.defaults()
			_, cancel, done := startAgent(t, opts)
			env.hub.waitStream(t)
			cancel()
			_ = waitRun(t, done)

			if _, _, enrolls, _, _ := env.hub.counters(); enrolls != 1 {
				t.Fatalf("a stale identity should trigger exactly one re-enrollment, got %d", enrolls)
			}
			if got := inspectIdentity(opts.Config, testMachine); !got.Enrolled {
				t.Fatal("after re-enrollment the local identity must be usable (paired and unexpired)")
			}
		})
	}
}
