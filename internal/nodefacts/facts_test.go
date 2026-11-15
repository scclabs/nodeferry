package nodefacts

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"testing"
	"time"
)

// selfSignedCA 生成一张自签 CA 证书（PEM），用于固定算法关系。
func selfSignedCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kubernetes"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestKubeadmJoinTokenHashEqualsPubkeyFingerprint(t *testing.T) {
	// 用自签证书固定算法关系：kubeadm 的 join hash == 公钥 SPKI 的 sha256 == 集群 CA 指纹；
	// 与"证书整体 DER 的 sha256"不同（早期实现正是后者，被门禁拦下）。
	pemBytes := selfSignedCA(t)
	fp, err := FingerprintFromCertPEM(pemBytes)
	if err != nil {
		t.Fatalf("指纹计算失败: %v", err)
	}
	hash, err := KubeadmJoinTokenHashFromPEM(pemBytes)
	if err != nil {
		t.Fatalf("join hash 计算失败: %v", err)
	}
	if hash != "sha256:"+fp {
		t.Fatalf("join hash(%s) 必须等于 sha256:+公钥指纹(%s)", hash, fp)
	}
	cert, err := parseCert(pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	derSum := sha256.Sum256(cert.Raw)
	if hash == "sha256:"+hex.EncodeToString(derSum[:]) {
		t.Fatal("join hash 不应该是证书 DER 的 sha256")
	}
}

// TestParseGPUFacts 固定 GPU 事实的解析：nvidia-smi 是否存在是
// “目标集群 operator 会不会重装宿主驱动”的分水岭，不能解析错。
func TestValidateToolsDirRejectsUnresolvedTilde(t *testing.T) {
	for _, bad := range []string{"~", "~/.nodeferry/tools"} {
		if err := validateToolsDir(bad); err == nil {
			t.Errorf("validateToolsDir(%q) 应当报错", bad)
		}
	}
	for _, good := range []string{"/root/.nodeferry/tools", "/srv/nodeferry", ""} {
		if err := validateToolsDir(good); err != nil {
			t.Errorf("validateToolsDir(%q) 不应报错: %v", good, err)
		}
	}
}

// TestFactsIdentityCarriesEveryMembershipInput 钉住 Facts → Identity 的映射**逐项**成立。
//
// 归属判据（contract.DeriveMembership）只认 Identity 里这几个量，而 facts 回执是 hub 手动刷新
// 归属的那条路（见 hub 的 absorbFactsIdentity）。少映射一项，刷新出来的归属就会凭这一项骗人：
// 漏 JoinSpecPresent 会把窗口内的机器报成"完整成员"，漏 ProxyUpstreams 会让"搬了一半"看着正常。
func TestFactsIdentityCarriesEveryMembershipInput(t *testing.T) {
	at := time.Date(2026, 11, 15, 23, 9, 41, 0, time.UTC)
	facts := Facts{
		CollectedAt:     at,
		CAFingerprint:   "aaaa",
		KubeletConf:     true,
		ClientCertCN:    "system:node:cn-192-168-3-53",
		KubeletState:    "active",
		ProxyUpstreams:  []string{"192.0.2.2"},
		JoinSpecPresent: true,
	}
	got := facts.Identity()
	if !got.CollectedAt.Equal(at) {
		t.Errorf("CollectedAt = %v，期望 %v（hub 靠它做单调合并）", got.CollectedAt, at)
	}
	if got.CAFingerprint != facts.CAFingerprint {
		t.Errorf("CAFingerprint = %q，期望 %q", got.CAFingerprint, facts.CAFingerprint)
	}
	if !got.KubeletConf {
		t.Error("KubeletConf 丢了：它是「身份齐不齐」的第一个输入")
	}
	if got.ClientCertCN != facts.ClientCertCN {
		t.Errorf("ClientCertCN = %q，期望 %q", got.ClientCertCN, facts.ClientCertCN)
	}
	if !got.KubeletActive {
		t.Error("KubeletState=active 必须映射成 KubeletActive=true")
	}
	if len(got.ProxyUpstreams) != 1 || got.ProxyUpstreams[0] != "192.0.2.2" {
		t.Errorf("ProxyUpstreams = %v，期望 [192.0.2.2]", got.ProxyUpstreams)
	}
	if !got.JoinSpecPresent {
		t.Error("JoinSpecPresent 丢了：窗口内的机器会被误判成完整成员")
	}

	// KubeletState 不是 active（含"拿不到"被记成 unknown）时，绝不能映射成 active。
	for _, state := range []string{"inactive", "unknown", ""} {
		if (Facts{KubeletState: state}).Identity().KubeletActive {
			t.Errorf("KubeletState=%q 不该映射成 active", state)
		}
	}
}

// TestIdentityHasCollectedAtRejectsEpochZero 钉住"带没带采集时刻"的判据。
//
// time.Unix(0, 0) 是 1970-01-01，不是 Go 的零值 Time：写成 IsZero 会把"没带"读成"1970 年采的"。
func TestIdentityHasCollectedAtRejectsEpochZero(t *testing.T) {
	if (Identity{}).HasCollectedAt() {
		t.Error("零值摘要没有采集时刻")
	}
	if (Identity{CollectedAt: time.Unix(0, 0)}).HasCollectedAt() {
		t.Error("collected_at_unix=0 是「没带」，不许当成 1970 年采的")
	}
	if !(Identity{CollectedAt: time.Unix(1, 0)}).HasCollectedAt() {
		t.Error("带了一个真实时刻就该算「带了」")
	}
}
