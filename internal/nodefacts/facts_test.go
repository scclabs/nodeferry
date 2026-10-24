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
	"strings"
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

func TestParseKVTabSeparated(t *testing.T) {
	out := "hostname\tn1\nkubelet_state\tactive\nkubelet_version\tv1.36.4\nca_b64\tAA=="
	kv, err := parseKV(out)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if kv["hostname"] != "n1" || kv["kubelet_state"] != "active" || kv["ca_b64"] != "AA==" {
		t.Fatalf("字段解析错误: %#v", kv)
	}
}

func TestParseKVMissingKeyIsError(t *testing.T) {
	// 关键字段缺失必须报错：bash 版正是"变量为空 → 比较通过"造成假绿灯。
	if _, err := parseKV("hostname\tn1\n"); err == nil {
		t.Fatal("缺少 kubelet_state 应当报错")
	}
}

func TestParseKVKeepsEqualSignInValue(t *testing.T) {
	kv, err := parseKV("kubelet_state\tactive\nunparsed_noise\nca_b64\tab=cd==")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if kv["ca_b64"] != "ab=cd==" {
		t.Fatalf("base64 里的 = 被截断: %q", kv["ca_b64"])
	}
	if !strings.Contains(kv["__unparsed"], "unparsed_noise") {
		t.Fatalf("无法解析的行应被记录，实际: %#v", kv)
	}
}

func TestSplitCSV(t *testing.T) {
	got := splitCSV("192.168.3.21,192.168.3.22,")
	if len(got) != 2 || got[0] != "192.168.3.21" {
		t.Fatalf("splitCSV = %#v", got)
	}
	if splitCSV("") != nil {
		t.Fatal("空串应返回 nil")
	}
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
