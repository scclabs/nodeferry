package identity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net/url"
	"strings"
	"testing"
)

// TestSANURI 证明 SAN 字符串的形态与"先规范化"这条规矩。
func TestSANURI(t *testing.T) {
	cases := []struct {
		name      string
		machineID string
		want      string
		wantErr   bool
	}{
		{"canonical value concatenated directly", testMachineID, "nodeferry://node/" + testMachineID, false},
		{"UUID form normalized first", "01234567-89AB-CDEF-0123-456789ABCDEF", "nodeferry://node/" + testMachineID, false},
		{"trailing newline normalized first", testMachineID + "\n", "nodeferry://node/" + testMachineID, false},
		{"invalid machine-id: error", "gpu-b2", "", true},
		{"empty machine-id: error", "", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SANURI(tc.machineID)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("SANURI(%q) should fail, but returned %q", tc.machineID, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SANURI(%q) should pass, but failed: %v", tc.machineID, err)
			}
			if got != tc.want {
				t.Fatalf("SANURI(%q) = %q, want %q", tc.machineID, got, tc.want)
			}
			// 生成出来的字符串必须能被解析回来：证书里的 SAN 就是字符串形态，
			// 拼装与解析一旦分叉，签出的证书在自检时会取不到身份。
			u, err := url.Parse(got)
			if err != nil {
				t.Fatalf("url.Parse(%q) failed: %v", got, err)
			}
			back, err := MachineIDFromURLs([]*url.URL{u})
			if err != nil {
				t.Fatalf("failed to parse SANURI result back: %v", err)
			}
			if back != testMachineID {
				t.Fatalf("parsed back to %q, want %q", back, testMachineID)
			}
		})
	}
}

// mustParseURLs 把字符串批量转成 *url.URL，转换失败直接终止用例。
func mustParseURLs(t *testing.T, raw ...string) []*url.URL {
	t.Helper()
	out := make([]*url.URL, 0, len(raw))
	for _, s := range raw {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatalf("test data %q is not a valid URL: %v", s, err)
		}
		out = append(out, u)
	}
	return out
}

// TestMachineIDFromURLs 覆盖"没有匹配 / 匹配一个 / 匹配多个"三类分支。
func TestMachineIDFromURLs(t *testing.T) {
	cases := []struct {
		name    string
		uris    []*url.URL
		want    string
		wantErr bool
	}{
		{"single match", mustParseURLs(t, SANPrefix+testMachineID), testMachineID, false},
		{"still found when mixed with other URIs", mustParseURLs(t, "https://example.com/whatever", SANPrefix+testMachineID), testMachineID, false},
		{"duplicate and consistent: no error", mustParseURLs(t, SANPrefix+testMachineID, SANPrefix+testMachineID), testMachineID, false},
		{"two different identities: error", mustParseURLs(t, SANPrefix+testMachineID, SANPrefix+testMachineID2), "", true},
		{"no match: error", mustParseURLs(t, "spiffe://cluster.local/ns/default"), "", true},
		{"empty list: error", nil, "", true},
		{"host not node: error", mustParseURLs(t, "nodeferry://other/"+testMachineID), "", true},
		{"invalid value in path: error", mustParseURLs(t, SANPrefix+"gpu-b2"), "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MachineIDFromURLs(tc.uris)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("should fail, but returned %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("should pass, but failed: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// testClientCertPEM 用给定 CA 真签一张客户端证书——SAN 路径只在"真签真解"里才可信，
// 手搓 x509.Certificate 结构体测不出编码/解码这一层。
func testClientCertPEM(t *testing.T, ca *CA, machineID string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating client key failed: %v", err)
	}
	certPEM, err := ca.IssueClient(machineID, &key.PublicKey, DefaultLeafValidity)
	if err != nil {
		t.Fatalf("issuing client cert failed: %v", err)
	}
	return certPEM
}

// TestMachineIDFromIssuedCert 用真签的证书验证 cert / PEM 两条取值路径。
func TestMachineIDFromIssuedCert(t *testing.T) {
	ca := testCA(t)
	// 故意传入 UUID 形态：签进证书的必须是规范化后的值。
	certPEM := testClientCertPEM(t, ca, "01234567-89AB-CDEF-0123-456789ABCDEF")

	cert, err := ParseCertPEM(certPEM)
	if err != nil {
		t.Fatalf("parsing issued cert failed: %v", err)
	}
	got, err := MachineIDFromCert(cert)
	if err != nil {
		t.Fatalf("failed to get machine-id from cert: %v", err)
	}
	if got != testMachineID {
		t.Fatalf("MachineIDFromCert = %q, want %q", got, testMachineID)
	}

	gotPEM, err := MachineIDFromCertPEM(certPEM)
	if err != nil {
		t.Fatalf("failed to get machine-id from PEM: %v", err)
	}
	if gotPEM != got {
		t.Fatalf("paths disagree: PEM path %q, cert path %q", gotPEM, got)
	}
}

// TestMachineIDFromCertWithoutIdentity 证明"没有身份 URI 就报错"，而不是返回空值。
//
// 这是准入路径上的关键行为：返回空字符串会被上层当成"未知身份"，从而有机会绕过名单核对。
func TestMachineIDFromCertWithoutIdentity(t *testing.T) {
	certPEM := testClientCertPEM(t, testCA(t), testMachineID)
	cert, err := ParseCertPEM(certPEM)
	if err != nil {
		t.Fatalf("parsing issued cert failed: %v", err)
	}
	// 现场抹掉 URIs，模拟"某张没有身份 SAN 的证书"（例如手工用 openssl 签的）。
	cert.URIs = nil
	if _, err := MachineIDFromCert(cert); err == nil {
		t.Fatal("cert without identity URI must error")
	}
	if _, err := MachineIDFromCert(nil); err == nil {
		t.Fatal("nil cert must error")
	}
}

// TestMachineIDFromCSR 用 x509.CreateCertificateRequest 造 CSR，SAN 走 URIs 字段。
func TestMachineIDFromCSR(t *testing.T) {
	t.Run("CSR with identity URI", func(t *testing.T) {
		_, csrPEM := testCSR(t, "01234567-89AB-CDEF-0123-456789ABCDEF")
		csr, err := ParseTestCSR(csrPEM)
		if err != nil {
			t.Fatalf("parsing CSR failed: %v", err)
		}
		got, err := MachineIDFromCSR(csr)
		if err != nil {
			t.Fatalf("failed to get machine-id from CSR: %v", err)
		}
		if got != testMachineID {
			t.Fatalf("MachineIDFromCSR = %q, want normalized %q", got, testMachineID)
		}
	})

	t.Run("CSR without identity URI: error", func(t *testing.T) {
		_, csrPEM := testCSR(t) // no machine-id given
		csr, err := ParseTestCSR(csrPEM)
		if err != nil {
			t.Fatalf("parsing CSR failed: %v", err)
		}
		if _, err := MachineIDFromCSR(csr); err == nil {
			t.Fatal("CSR without identity URI must error")
		}
		if _, err := MachineIDFromCSR(nil); err == nil {
			t.Fatal("nil CSR must error")
		}
	})
}

// TestParseCertPEMRejectsNonCert 覆盖"拿错文件"的常见形态。
func TestParseCertPEMRejectsNonCert(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
	}{
		{"empty bytes", nil},
		{"plain text", []byte("this is not a certificate")},
		{"private key PEM", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("x")})},
		{"CERTIFICATE block is not DER", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not-der")})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCertPEM(tc.in); err == nil {
				t.Fatal("invalid input must error")
			}
		})
	}
}

// TestParseCertPEMErrorMessageIsActionable 检查错误信息里点出了 PEM 块类型，
// 而不是笼统的 "malformed certificate"。
func TestParseCertPEMErrorMessageIsActionable(t *testing.T) {
	_, err := ParseCertPEM(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("x")}))
	if err == nil {
		t.Fatal("parsing private key PEM as a cert must error")
	}
	if !strings.Contains(err.Error(), "EC PRIVATE KEY") {
		t.Errorf("error should name the actual PEM block type to catch swapped files; got: %v", err)
	}
}

// testCSR 造一份自签名的 CSR，machineIDs 会作为 nodeferry 身份 URI 放进 SAN。
// 返回解析后的对象与 PEM 两种形态，供不同用例使用。
func testCSR(t *testing.T, machineIDs ...string) (*x509.CertificateRequest, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating CSR key failed: %v", err)
	}
	tmpl := &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "nodeferry-agent"},
	}
	for _, id := range machineIDs {
		uri, err := SANURI(id)
		if err != nil {
			t.Fatalf("failed to build CSR SAN URI: %v", err)
		}
		u, err := url.Parse(uri)
		if err != nil {
			t.Fatalf("parsing SAN URI %q failed: %v", uri, err)
		}
		tmpl.URIs = append(tmpl.URIs, u)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatalf("generating CSR failed: %v", err)
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		t.Fatalf("parsing the freshly generated CSR failed: %v", err)
	}
	return csr, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// ParseTestCSR 只是把 PEM 解成 CSR 对象的小工具（与生产代码的 ParseCertPEM 对称）。
func ParseTestCSR(csrPEM []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(csrPEM)
	return x509.ParseCertificateRequest(block.Bytes)
}
