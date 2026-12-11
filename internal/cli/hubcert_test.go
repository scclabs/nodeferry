package cli

// `hub cert renew` 的命令行层测试：钉住的是对外契约——续期后磁盘上的证书换了、
// CA 字节不动、SAN 只增不减、失败时磁盘不变、退出码分类正确。
// 签发与落盘的细节在 internal/identity 里有单测，这里不重复。

import (
	"bytes"
	"context"
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/identity"
)

// hubCertFixture 在 roleHome（$HOME/.nodeferry）下写一份可用的执行机配置，并用 InitHubCA 签出
// 一套 CA 与服务端证书（SAN = hosts）。PKI 落点取配置的默认值（$HOME/.nodeferry/pki/），
// 与真实执行机是同一个位置：测试走的就是生产的路径解析。
func hubCertFixture(t *testing.T, hosts ...string) identity.CAFiles {
	t.Helper()
	dir := roleHome(t)
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), validExecYAML)
	pki := filepath.Join(dir, "pki")
	files := identity.CAFiles{
		CACert:     filepath.Join(pki, "ca.crt"),
		CAKey:      filepath.Join(pki, "ca.key"),
		ServerCert: filepath.Join(pki, "hub.crt"),
		ServerKey:  filepath.Join(pki, "hub.key"),
	}
	if _, err := identity.InitHubCA(files, "nodeferry-test-ca", hosts); err != nil {
		t.Fatalf("fixture: InitHubCA failed: %v", err)
	}
	return files
}

// runHubCert 以 `nodeferry hub cert <args...>` 执行一次，返回 stdout、stderr 与错误。
func runHubCert(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut
	root := app.NewRootCmd()
	root.SetArgs(append([]string{"hub", "cert"}, args...))
	err := root.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func readLeaf(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	leaf, err := identity.ParseCertPEM(mustRead(t, path))
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return leaf
}

// sanOf 把证书的 SAN（IP 与 DNS）拍平成字符串列表。
func sanOf(c *x509.Certificate) []string {
	var out []string
	for _, ip := range c.IPAddresses {
		out = append(out, ip.String())
	}
	return append(out, c.DNSNames...)
}

func containsAll(have []string, want ...string) (string, bool) {
	for _, w := range want {
		found := false
		for _, h := range have {
			if h == w {
				found = true
				break
			}
		}
		if !found {
			return w, false
		}
	}
	return "", true
}

func TestHubCertRenewRenewsServerCertificate(t *testing.T) {
	files := hubCertFixture(t, "192.0.2.10", "nodeferry-hub.test")
	oldLeaf := readLeaf(t, files.ServerCert)
	caBefore := mustRead(t, files.CACert)

	out, _, err := runHubCert(t, "renew")
	if err != nil {
		t.Fatalf("renew should succeed (exit 0), got %v", err)
	}

	newLeaf := readLeaf(t, files.ServerCert)
	if newLeaf.SerialNumber.Cmp(oldLeaf.SerialNumber) == 0 {
		t.Fatal("the server certificate on disk must be replaced: serial is unchanged")
	}
	// 输出的序列号与到期时间必须与磁盘上的新证书一致（与 hub 的热加载日志同一种写法，便于对照）。
	if !strings.Contains(out, newLeaf.SerialNumber.String()) {
		t.Errorf("output should print the new serial %s:\n%s", newLeaf.SerialNumber, out)
	}
	if want := newLeaf.NotAfter.UTC().Format(time.RFC3339); !strings.Contains(out, want) {
		t.Errorf("output should print the new expiry %s:\n%s", want, out)
	}
	if !bytes.Equal(mustRead(t, files.CACert), caBefore) {
		t.Fatal("the CA certificate must not change: agents pin its fingerprint")
	}
	if missing, ok := containsAll(sanOf(newLeaf), sanOf(oldLeaf)...); !ok {
		t.Errorf("the renewed SAN must keep the old names; %s is missing", missing)
	}
	if err := identity.VerifyHubCA(files); err != nil {
		t.Fatalf("the renewed certificate must still be issued by the same CA and pair with its key: %v", err)
	}
}

func TestHubCertRenewAddsSAN(t *testing.T) {
	files := hubCertFixture(t, "198.51.100.7")

	if _, _, err := runHubCert(t, "renew", "--add-san", "192.0.2.10"); err != nil {
		t.Fatalf("renew --add-san should succeed, got %v", err)
	}
	san := sanOf(readLeaf(t, files.ServerCert))
	if missing, ok := containsAll(san, "198.51.100.7", "192.0.2.10"); !ok {
		t.Fatalf("the renewed SAN must hold the old and the added address; %s missing, SAN = %v", missing, san)
	}
}

func TestHubCertRenewFailsWithoutCA(t *testing.T) {
	files := hubCertFixture(t, "192.0.2.10")
	if err := os.Remove(files.CACert); err != nil {
		t.Fatal(err)
	}
	certBefore := mustRead(t, files.ServerCert)
	keyBefore := mustRead(t, files.ServerKey)

	_, _, err := runHubCert(t, "renew")
	if err == nil {
		t.Fatal("renew without a CA must fail")
	}
	if code, _ := exitCodeOf(err); code != 1 {
		t.Fatalf("a missing CA is a real failure (exit 1), got %d: %v", code, err)
	}
	if !strings.Contains(err.Error(), files.CACert) {
		t.Errorf("the error must name the CA path %s: %v", files.CACert, err)
	}
	// 失败时磁盘不动：旧证书与旧私钥原样在，且没有残留的临时文件。
	if !bytes.Equal(mustRead(t, files.ServerCert), certBefore) || !bytes.Equal(mustRead(t, files.ServerKey), keyBefore) {
		t.Fatal("a failed renewal must leave the server certificate and key untouched")
	}
	entries, err := os.ReadDir(filepath.Dir(files.ServerCert))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("a failed renewal must not leave temp files behind: %s", e.Name())
		}
	}
}

func TestHubCertRenewUsageError(t *testing.T) {
	files := hubCertFixture(t, "192.0.2.10")
	serialBefore := readLeaf(t, files.ServerCert).SerialNumber

	cases := [][]string{
		{"renew", "--add-san", ""},    // 空串：identity 会静默跳过，必须在这里拦成用法错误
		{"renew", "--add-san", "  "},  // 只有空白同理
		{"renew", "extra-positional"}, // 位置参数
		{"renew", "--nope"},           // 未知标志
		{"renwe"},                     // 拼错的子命令：不得退 0 打印帮助就了事
	}
	for _, args := range cases {
		_, _, err := runHubCert(t, args...)
		if err == nil || !isUsageErr(err) {
			t.Errorf("hub cert %q should be a usage error (exit 2), got %v", args, err)
		}
	}
	if got := readLeaf(t, files.ServerCert).SerialNumber; got.Cmp(serialBefore) != 0 {
		t.Fatal("a usage error must not touch the certificate on disk")
	}
}
