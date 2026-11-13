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
		{"规范值直接拼", testMachineID, "nodeferry://node/" + testMachineID, false},
		{"UUID 形态先规范化", "01234567-89AB-CDEF-0123-456789ABCDEF", "nodeferry://node/" + testMachineID, false},
		{"带换行先规范化", testMachineID + "\n", "nodeferry://node/" + testMachineID, false},
		{"非法 machine-id 报错", "gpu-b2", "", true},
		{"空 machine-id 报错", "", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SANURI(tc.machineID)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("SANURI(%q) 应当报错，却返回 %q", tc.machineID, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SANURI(%q) 应当通过，却报错: %v", tc.machineID, err)
			}
			if got != tc.want {
				t.Fatalf("SANURI(%q) = %q，期望 %q", tc.machineID, got, tc.want)
			}
			// 生成出来的字符串必须能被解析回来：证书里的 SAN 就是字符串形态，
			// 拼装与解析一旦分叉，签出的证书在自检时会取不到身份。
			u, err := url.Parse(got)
			if err != nil {
				t.Fatalf("url.Parse(%q) 失败: %v", got, err)
			}
			back, err := MachineIDFromURLs([]*url.URL{u})
			if err != nil {
				t.Fatalf("把 SANURI 的结果解析回来失败: %v", err)
			}
			if back != testMachineID {
				t.Fatalf("解析回来得到 %q，期望 %q", back, testMachineID)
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
			t.Fatalf("测试数据 %q 不是合法 URL: %v", s, err)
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
		{"单个匹配", mustParseURLs(t, SANPrefix+testMachineID), testMachineID, false},
		{"混合其它 URI 时仍能取到", mustParseURLs(t, "https://example.com/whatever", SANPrefix+testMachineID), testMachineID, false},
		{"重复且一致不报错", mustParseURLs(t, SANPrefix+testMachineID, SANPrefix+testMachineID), testMachineID, false},
		{"两个不同身份报错", mustParseURLs(t, SANPrefix+testMachineID, SANPrefix+testMachineID2), "", true},
		{"没有匹配报错", mustParseURLs(t, "spiffe://cluster.local/ns/default"), "", true},
		{"空列表报错", nil, "", true},
		{"host 不是 node 报错", mustParseURLs(t, "nodeferry://other/"+testMachineID), "", true},
		{"路径里的值非法报错", mustParseURLs(t, SANPrefix+"gpu-b2"), "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MachineIDFromURLs(tc.uris)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("应当报错，却返回 %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("应当通过，却报错: %v", err)
			}
			if got != tc.want {
				t.Fatalf("得到 %q，期望 %q", got, tc.want)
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
		t.Fatalf("生成客户端私钥失败: %v", err)
	}
	certPEM, err := ca.IssueClient(machineID, &key.PublicKey, DefaultLeafValidity)
	if err != nil {
		t.Fatalf("签发客户端证书失败: %v", err)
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
		t.Fatalf("解析签出的证书失败: %v", err)
	}
	got, err := MachineIDFromCert(cert)
	if err != nil {
		t.Fatalf("从证书取 machine-id 失败: %v", err)
	}
	if got != testMachineID {
		t.Fatalf("MachineIDFromCert = %q，期望 %q", got, testMachineID)
	}

	gotPEM, err := MachineIDFromCertPEM(certPEM)
	if err != nil {
		t.Fatalf("从 PEM 取 machine-id 失败: %v", err)
	}
	if gotPEM != got {
		t.Fatalf("两条路径结果不一致：PEM 路径 %q，cert 路径 %q", gotPEM, got)
	}
}

// TestMachineIDFromCertWithoutIdentity 证明"没有身份 URI 就报错"，而不是返回空值。
//
// 这是准入路径上的关键行为：返回空字符串会被上层当成"未知身份"，从而有机会绕过名单核对。
func TestMachineIDFromCertWithoutIdentity(t *testing.T) {
	certPEM := testClientCertPEM(t, testCA(t), testMachineID)
	cert, err := ParseCertPEM(certPEM)
	if err != nil {
		t.Fatalf("解析签出的证书失败: %v", err)
	}
	// 现场抹掉 URIs，模拟"某张没有身份 SAN 的证书"（例如手工用 openssl 签的）。
	cert.URIs = nil
	if _, err := MachineIDFromCert(cert); err == nil {
		t.Fatal("没有身份 URI 的证书必须报错")
	}
	if _, err := MachineIDFromCert(nil); err == nil {
		t.Fatal("nil 证书必须报错")
	}
}

// TestMachineIDFromCSR 用 x509.CreateCertificateRequest 造 CSR，SAN 走 URIs 字段。
func TestMachineIDFromCSR(t *testing.T) {
	t.Run("带身份 URI 的 CSR", func(t *testing.T) {
		_, csrPEM := testCSR(t, "01234567-89AB-CDEF-0123-456789ABCDEF")
		csr, err := ParseTestCSR(csrPEM)
		if err != nil {
			t.Fatalf("解析 CSR 失败: %v", err)
		}
		got, err := MachineIDFromCSR(csr)
		if err != nil {
			t.Fatalf("从 CSR 取 machine-id 失败: %v", err)
		}
		if got != testMachineID {
			t.Fatalf("MachineIDFromCSR = %q，期望规范化后的 %q", got, testMachineID)
		}
	})

	t.Run("没有身份 URI 的 CSR 报错", func(t *testing.T) {
		_, csrPEM := testCSR(t) // 不给任何 machine-id
		csr, err := ParseTestCSR(csrPEM)
		if err != nil {
			t.Fatalf("解析 CSR 失败: %v", err)
		}
		if _, err := MachineIDFromCSR(csr); err == nil {
			t.Fatal("没有身份 URI 的 CSR 必须报错")
		}
		if _, err := MachineIDFromCSR(nil); err == nil {
			t.Fatal("nil CSR 必须报错")
		}
	})
}

// TestParseCertPEMRejectsNonCert 覆盖"拿错文件"的常见形态。
func TestParseCertPEMRejectsNonCert(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
	}{
		{"空字节", nil},
		{"裸文本", []byte("这不是证书")},
		{"私钥 PEM", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("x")})},
		{"CERIFICATE 块内不是 DER", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not-der")})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCertPEM(tc.in); err == nil {
				t.Fatal("非法输入必须报错")
			}
		})
	}
}

// TestParseCertPEMErrorMessageIsActionable 检查错误信息里点出了 PEM 块类型，
// 而不是笼统的 "malformed certificate"。
func TestParseCertPEMErrorMessageIsActionable(t *testing.T) {
	_, err := ParseCertPEM(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("x")}))
	if err == nil {
		t.Fatal("私钥 PEM 当作证书解析必须报错")
	}
	if !strings.Contains(err.Error(), "EC PRIVATE KEY") {
		t.Errorf("错误信息里应点名实际的 PEM 块类型，便于发现文件写反；实际: %v", err)
	}
}

// testCSR 造一份自签名的 CSR，machineIDs 会作为 nodeferry 身份 URI 放进 SAN。
// 返回解析后的对象与 PEM 两种形态，供不同用例使用。
func testCSR(t *testing.T, machineIDs ...string) (*x509.CertificateRequest, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成 CSR 私钥失败: %v", err)
	}
	tmpl := &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "nodeferry-agent"},
	}
	for _, id := range machineIDs {
		uri, err := SANURI(id)
		if err != nil {
			t.Fatalf("构造 CSR 的 SAN URI 失败: %v", err)
		}
		u, err := url.Parse(uri)
		if err != nil {
			t.Fatalf("解析 SAN URI %q 失败: %v", uri, err)
		}
		tmpl.URIs = append(tmpl.URIs, u)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatalf("生成 CSR 失败: %v", err)
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		t.Fatalf("解析刚生成的 CSR 失败: %v", err)
	}
	return csr, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// ParseTestCSR 只是把 PEM 解成 CSR 对象的小工具（与生产代码的 ParseCertPEM 对称）。
func ParseTestCSR(csrPEM []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(csrPEM)
	return x509.ParseCertificateRequest(block.Bytes)
}
