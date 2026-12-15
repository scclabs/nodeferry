package identity

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"math/big"
	"testing"
)

// TestCheckLeafPublicKey 覆盖 CSR 公钥强度下限：合法 agent 生成的是 ECDSA P-256，
// 必须通过；RSA 位数与 ECDSA 曲线在下限内/外的各种输入必须被拒绝。
// 全部密钥在内存里生成；不读取任何真实密钥文件。超大位数的 RSA 只构造
// *rsa.PublicKey 结构体（N 为指定位数的整数），不生成真实密钥。
func TestCheckLeafPublicKey(t *testing.T) {
	mustOK := func(t *testing.T, pub any) {
		t.Helper()
		if err := checkLeafPublicKey(pub); err != nil {
			t.Fatalf("checkLeafPublicKey rejected an allowed key: %v", err)
		}
	}
	mustReject := func(t *testing.T, pub any) {
		t.Helper()
		if err := checkLeafPublicKey(pub); err == nil {
			t.Fatal("checkLeafPublicKey accepted a key that must be rejected")
		}
	}
	// rsaWithBits 只构造结构体：N 的位长为 bits，足以验证位数判据，无需真实密钥。
	rsaWithBits := func(bits int) *rsa.PublicKey {
		return &rsa.PublicKey{N: new(big.Int).Lsh(big.NewInt(1), uint(bits-1)), E: 65537}
	}

	t.Run("agent-generated P-256 key accepted", func(t *testing.T) {
		// 与 internal/agent/enroll.go 的 newCertificateRequest 生成的密钥一致。
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, &key.PublicKey)
	})

	t.Run("nil public key rejected", func(t *testing.T) {
		mustReject(t, nil)
	})

	t.Run("RSA 1024 rejected", func(t *testing.T) {
		key, err := rsa.GenerateKey(rand.Reader, 1024)
		if err != nil {
			t.Fatal(err)
		}
		mustReject(t, &key.PublicKey)
	})

	t.Run("RSA 2048 accepted", func(t *testing.T) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, &key.PublicKey)
	})

	t.Run("RSA 3072 accepted", func(t *testing.T) {
		key, err := rsa.GenerateKey(rand.Reader, 3072)
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, &key.PublicKey)
	})

	t.Run("RSA 2047 bits rejected (boundary)", func(t *testing.T) {
		mustReject(t, rsaWithBits(2047))
	})

	t.Run("RSA 8192 accepted (boundary)", func(t *testing.T) {
		mustOK(t, rsaWithBits(8192))
	})

	t.Run("RSA 8193 rejected (boundary)", func(t *testing.T) {
		mustReject(t, rsaWithBits(8193))
	})

	t.Run("RSA nil modulus rejected", func(t *testing.T) {
		mustReject(t, &rsa.PublicKey{})
	})

	t.Run("ECDSA P-224 rejected", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		mustReject(t, &key.PublicKey)
	})

	t.Run("ECDSA P-256 accepted", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, &key.PublicKey)
	})

	t.Run("ECDSA P-384 accepted", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, &key.PublicKey)
	})

	t.Run("ECDSA P-521 accepted", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, &key.PublicKey)
	})

	t.Run("ECDSA nil curve rejected", func(t *testing.T) {
		mustReject(t, &ecdsa.PublicKey{})
	})

	t.Run("ed25519 accepted", func(t *testing.T) {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, pub)
	})

	t.Run("unsupported type rejected", func(t *testing.T) {
		mustReject(t, struct{}{})
	})
}
