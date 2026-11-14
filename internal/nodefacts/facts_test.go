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
