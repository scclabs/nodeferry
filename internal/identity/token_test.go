package identity

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestNewToken 证明 token 是随机的、且生成的形态能被 ParseToken 原样读回。
//
// "两次不同"这条不能省：一个返回固定值的实现（例如忘了读随机数）在其他用例里
// 都能通过，只有这里会露馅。
func TestNewToken(t *testing.T) {
	first, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken failed: %v", err)
	}
	second, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken failed: %v", err)
	}
	if first.Equal(second) {
		t.Fatal("two NewToken calls gave identical results; randomness is broken")
	}
	if first.ID == second.ID {
		t.Fatal("two NewToken calls gave the same ID")
	}
	if first.Secret == second.Secret {
		t.Fatal("two NewToken calls gave the same Secret")
	}

	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, tok := range []Token{first, second} {
		if !hex32.MatchString(tok.ID) {
			t.Errorf("token ID should be 32 lowercase hex chars, got %q", tok.ID)
		}
		if !hex32.MatchString(tok.Secret) {
			t.Errorf("token Secret should be 32 lowercase hex chars, got %q", tok.Secret)
		}
		back, err := ParseToken(tok.String())
		if err != nil {
			t.Fatalf("ParseToken(%q) failed: %v", tok.String(), err)
		}
		if !back.Equal(tok) {
			t.Errorf("String/ParseToken round trip mismatch: %+v vs %+v", back, tok)
		}
	}
}

// TestParseToken 覆盖段数、长度、字符集三条严格规则。
func TestParseToken(t *testing.T) {
	const (
		id     = "0123456789abcdef0123456789abcdef"
		secret = "fedcba9876543210fedcba9876543210"
	)
	cases := []struct {
		name    string
		in      string
		want    Token
		wantErr bool
	}{
		{"ok", id + "." + secret, Token{ID: id, Secret: secret}, false},
		{"uppercase hex normalized to lowercase", strings.ToUpper(id) + "." + strings.ToUpper(secret), Token{ID: id, Secret: secret}, false},
		{"missing both parts", id, Token{}, true},
		{"missing secret (trailing dot)", id + ".", Token{}, true},
		{"missing id (leading dot)", "." + secret, Token{}, true},
		{"extra segment", id + "." + secret + ".extra", Token{}, true},
		{"id length wrong", id[:31] + "." + secret, Token{}, true},
		{"secret length wrong", id + "." + secret[:31], Token{}, true},
		{"id not hex", "0123456789abcdef0123456789abcdeg." + secret, Token{}, true},
		{"secret not hex", id + ".0123456789abcdef0123456789abcdeg", Token{}, true},
		{"empty string", "", Token{}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseToken(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseToken(%q) should fail, but returned %+v", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseToken(%q) should pass, but failed: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ParseToken(%q) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

// TestTokenEqual 覆盖"只有 Secret 不同"这种最容易被 == 写错的情形。
func TestTokenEqual(t *testing.T) {
	base, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken failed: %v", err)
	}
	other, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken failed: %v", err)
	}

	cases := []struct {
		name string
		a, b Token
		want bool
	}{
		{"same token", base, base, true},
		{"ID and Secret both differ", base, other, false},
		{"only Secret differs", Token{ID: base.ID, Secret: other.Secret}, base, false},
		{"only ID differs", Token{ID: other.ID, Secret: base.Secret}, base, false},
		{"zero value vs zero value", Token{}, Token{}, true},
		{"zero value vs real token", Token{}, base, false},
		{"different lengths do not panic", Token{ID: "abc", Secret: "def"}, base, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.a.Equal(tc.b); got != tc.want {
				t.Errorf("Equal = %v, want %v", got, tc.want)
			}
			// Equal 必须是对称的：只有一侧比较的实现会在准入/自检两侧出现不一致。
			if got := tc.b.Equal(tc.a); got != tc.want {
				t.Errorf("reverse Equal = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestTokenFileSaveLoadRoundTrip 覆盖 Save → LoadTokenFile 往返与文件权限。
func TestTokenFileSaveLoadRoundTrip(t *testing.T) {
	ca := testCA(t)
	tok, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken failed: %v", err)
	}
	fp, err := Fingerprint(ca.CertPEM)
	if err != nil {
		t.Fatalf("computing CA fingerprint failed: %v", err)
	}

	want := TokenFile{
		Hub:           "192.0.2.10:27443",
		Token:         tok.String(),
		CACertPEM:     string(ca.CertPEM),
		CAFingerprint: fp,
		MachineID:     testMachineID,
	}
	dir := filepath.Join(t.TempDir(), "enroll")
	path := filepath.Join(dir, "token.yaml")
	if err := want.Save(path); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	got, err := LoadTokenFile(path)
	if err != nil {
		t.Fatalf("LoadTokenFile failed: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("content mismatch after round trip:\ngot %+v\nwant %+v", got, want)
	}

	if runtime.GOOS == "windows" {
		t.Log("unix permission bits are not checked on windows")
		return
	}
	// 文件里有 token 与信任锚：0600 是安全要求而不是风格问题。
	assertPerm(t, path, 0o600, "token file")
	assertPerm(t, dir, 0o700, "token file dir")
}

// TestTokenFileSaveOverwrites 证明重复投放（重新入网拿新 token）能覆盖旧文件，而不是失败。
func TestTokenFileSaveOverwrites(t *testing.T) {
	ca := testCA(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "token.yaml")

	first := TokenFile{Hub: "192.0.2.10:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)}
	if err := first.Save(path); err != nil {
		t.Fatalf("first Save failed: %v", err)
	}
	second := TokenFile{Hub: "192.0.2.11:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)}
	if err := second.Save(path); err != nil {
		t.Fatalf("overwriting Save failed: %v", err)
	}

	got, err := LoadTokenFile(path)
	if err != nil {
		t.Fatalf("LoadTokenFile failed: %v", err)
	}
	if got.Hub != second.Hub {
		t.Errorf("hub after overwrite = %q, want %q", got.Hub, second.Hub)
	}
}

// TestParseTokenFileRejectsUnknownKey 是"写错的键必须报错而不是被忽略"这条要求的正面用例。
func TestParseTokenFileRejectsUnknownKey(t *testing.T) {
	ca := testCA(t)
	good := TokenFile{Hub: "192.0.2.10:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)}
	data, err := yaml.Marshal(good)
	if err != nil {
		t.Fatalf("failed to build test YAML: %v", err)
	}

	if _, err := ParseTokenFile(data); err != nil {
		t.Fatalf("valid content should not error: %v", err)
	}

	// 典型笔误：把 caCert 写成 caCrt。
	bad := strings.Replace(string(data), "caCert:", "caCrt:", 1)
	_, err = ParseTokenFile([]byte(bad))
	if err == nil {
		t.Fatal("unknown key caCrt must error (silently ignoring it would yield a TokenFile with no trust anchor)")
	}
	if !strings.Contains(err.Error(), "caCrt") {
		t.Errorf("error should name the unknown key; got: %v", err)
	}

	if _, err := ParseTokenFile(nil); err == nil {
		t.Error("empty file must error")
	}
}

// TestValidate 覆盖每一个必须拒绝的原因，外加一个正常用例。
func TestValidate(t *testing.T) {
	ca := testCA(t)
	caPEM := string(ca.CertPEM)
	fp, err := Fingerprint(ca.CertPEM)
	if err != nil {
		t.Fatalf("computing CA fingerprint failed: %v", err)
	}
	valid := mustTokenString(t)

	cases := []struct {
		name    string
		tf      TokenFile
		wantErr bool
	}{
		{"all valid", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM}, false},
		{"with matching fingerprint", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM, CAFingerprint: fp}, false},
		{"fingerprint differing only in case counts as matching", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM, CAFingerprint: strings.ToUpper(fp)}, false},
		{"with pre-registered machineId", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM, MachineID: testMachineID}, false},
		{"hub empty", TokenFile{Hub: "", Token: valid, CACertPEM: caPEM}, true},
		{"hub whitespace only", TokenFile{Hub: "   ", Token: valid, CACertPEM: caPEM}, true},
		{"token invalid", TokenFile{Hub: "192.0.2.10:27443", Token: "not-a-token", CACertPEM: caPEM}, true},
		{"token empty", TokenFile{Hub: "192.0.2.10:27443", Token: "", CACertPEM: caPEM}, true},
		{"caCert is not a certificate", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: "this is not a PEM certificate"}, true},
		{"caCert empty", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: ""}, true},
		{"fingerprint does not match caCert", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM, CAFingerprint: strings.Repeat("ab", 32)}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.tf.Validate()
			if tc.wantErr && err == nil {
				t.Fatal("should fail, but passed")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("should pass, but failed: %v", err)
			}
		})
	}
}

// TestValidateFingerprintMismatchMessage 证明不一致时错误里同时给出两个值，
// 让人能一眼判断是文件错了还是登记的指纹错了。
func TestValidateFingerprintMismatchMessage(t *testing.T) {
	ca := testCA(t)
	wrong := strings.Repeat("ab", 32)
	tf := TokenFile{Hub: "192.0.2.10:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM), CAFingerprint: wrong}

	err := tf.Validate()
	if err == nil {
		t.Fatal("fingerprint mismatch must error")
	}
	msg := err.Error()
	if !strings.Contains(msg, wrong) {
		t.Errorf("error should contain the fingerprint written in the file %q; got: %s", wrong, msg)
	}
	want, err := Fingerprint(ca.CertPEM)
	if err != nil {
		t.Fatalf("computing CA fingerprint failed: %v", err)
	}
	if !strings.Contains(msg, want) {
		t.Errorf("error should contain the computed fingerprint %q; got: %s", want, msg)
	}
}

// TestLoadTokenFileValidates 证明 LoadTokenFile 是"读 + 解析 + 校验"一步到位：
// 内容不全的文件必须在加载处就失败，而不是等 agent 发起连接。
func TestLoadTokenFileValidates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.yaml")
	// 语法正确但 hub 为空：只有 Validate 才会拦下它。
	writeTestFile(t, path, "token: "+mustTokenString(t)+"\ncaCert: |\n  x\n")

	if _, err := LoadTokenFile(path); err == nil {
		t.Fatal("incomplete token file must fail to load")
	}
	if _, err := LoadTokenFile(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("missing file must error")
	}
}

// TestSaveTokenFileDirCreated 证明 Save 会自己建目录（投放脚本常把文件写进还不存在的目录）。
func TestSaveTokenFileDirCreated(t *testing.T) {
	ca := testCA(t)
	path := filepath.Join(t.TempDir(), "a", "b", "token.yaml")
	tf := TokenFile{Hub: "192.0.2.10:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)}

	if err := tf.Save(path); err != nil {
		t.Fatalf("Save should create the dir automatically, but failed: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file was not written: %v", err)
	}
	// 落盘后不应留下临时文件（凭据残留比普通垃圾危险）。
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("reading dir failed: %v", err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("dir should contain only the token file, but also has: %v", names)
	}
}

// 以下用例钉住"错误文案不回显 token 的任何值"：整串与任一段都不许出现在 err.Error() 里。
// 占位串是明显的假值（deadbeef / cafebabe 重复），与真实 token 无关。
const (
	echoID     = "deadbeefdeadbeefdeadbeefdeadbeef"
	echoSecret = "cafebabecafebabecafebabecafebabe"
)

// assertNoTokenEcho 断言 err 存在，且不含输入整串，也不含输入按 '.' 切出的任一段（长度 ≥ 8，避免空串误判）。
func assertNoTokenEcho(t *testing.T, err error, input string) {
	t.Helper()
	if err == nil {
		t.Fatalf("input %q should fail, but passed", input)
	}
	msg := err.Error()
	for _, piece := range append([]string{input}, strings.Split(input, ".")...) {
		if len(piece) >= 8 && strings.Contains(msg, piece) {
			t.Errorf("error echoes token input %q: %s", piece, msg)
		}
	}
}

// TestParseTokenErrorDoesNotEchoInput 覆盖段数、截断、多余字符、非法字符等畸形输入。
func TestParseTokenErrorDoesNotEchoInput(t *testing.T) {
	cases := []struct{ name, in string }{
		{"extra segment", echoID + "." + echoSecret + ".extra"},
		{"trailing quote copied", echoID + "." + echoSecret + `"`},
		{"pasted note after secret", echoID + "." + echoSecret + " see ticket"},
		{"secret truncated", echoID + "." + echoSecret[:20]},
		{"id truncated", echoID[:20] + "." + echoSecret},
		{"secret has non-hex character", echoID + ".cafebabecafebabecafebabecafebabg"},
		{"id has non-hex character", "deadbeefdeadbeefdeadbeefdeadbeeg." + echoSecret},
		{"single segment", echoID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseToken(tc.in)
			assertNoTokenEcho(t, err, tc.in)
		})
	}
}

// TestValidateTokenErrorDoesNotEchoToken 证明 Validate 包装 ParseToken 的错误时不带出 token 值。
func TestValidateTokenErrorDoesNotEchoToken(t *testing.T) {
	ca := testCA(t)
	bad := echoID + "." + echoSecret[:20]
	tf := TokenFile{Hub: "192.0.2.10:27443", Token: bad, CACertPEM: string(ca.CertPEM)}
	assertNoTokenEcho(t, tf.Validate(), bad)
}

// TestLoadTokenFileErrorDoesNotEchoToken 证明从文件加载时的校验错误同样不带出 token 值。
func TestLoadTokenFileErrorDoesNotEchoToken(t *testing.T) {
	ca := testCA(t)
	bad := echoID + "." + echoSecret[:20]
	path := filepath.Join(t.TempDir(), "token.yaml")
	tf := TokenFile{Hub: "192.0.2.10:27443", Token: bad, CACertPEM: string(ca.CertPEM)}
	if err := tf.Save(path); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	_, err := LoadTokenFile(path)
	assertNoTokenEcho(t, err, bad)
}

// TestParseTokenFileErrorDoesNotEchoToken 证明 YAML 语法错误的文案不带出同一文件里的 token 值。
func TestParseTokenFileErrorDoesNotEchoToken(t *testing.T) {
	data := []byte("token: " + echoID + "." + echoSecret + "\ncaCert: [unclosed\n")
	_, err := ParseTokenFile(data)
	assertNoTokenEcho(t, err, echoID+"."+echoSecret)
}

// TestParseTokenFileTypeErrorDoesNotEchoScalar 证明 yaml 的类型错误（整个文件是一个裸 token 标量）
// 不会把标量的前缀带进错误：yaml.v3 会回显前 7 个字符，那已经是 ID 段的一部分。
func TestParseTokenFileTypeErrorDoesNotEchoScalar(t *testing.T) {
	in := echoID + "." + echoSecret
	_, err := ParseTokenFile([]byte(in + "\n"))
	assertNoTokenEcho(t, err, in)
	if err != nil && strings.Contains(err.Error(), in[:7]) {
		t.Errorf("error echoes a prefix of the token: %s", err)
	}
}

// mustTokenString 造一枚测试 token 的字符串形态。
func mustTokenString(t *testing.T) string {
	t.Helper()
	tok, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken failed: %v", err)
	}
	return tok.String()
}

// 入网凭据文件的第二份 YAML 文档此前会被静默忽略：其中的 caCert 或 token 不生效，却不报错。
// 末尾单独的 `---` 是空文档，不含内容，必须仍然合法。
func TestParseTokenFileRejectsSecondDocument(t *testing.T) {
	ca := testCA(t)
	good := TokenFile{Hub: "192.0.2.10:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)}
	data, err := yaml.Marshal(good)
	if err != nil {
		t.Fatalf("failed to build test YAML: %v", err)
	}

	if _, err := ParseTokenFile(append(append([]byte{}, data...), []byte("---\ncaCert: x\n")...)); err == nil {
		t.Fatal("a second YAML document must be an error: it would be silently ignored")
	}
	if _, err := ParseTokenFile(append(append([]byte{}, data...), []byte("---\n")...)); err != nil {
		t.Errorf("a trailing separator with nothing after it must still parse: %v", err)
	}
}

// 超过 1 MiB 的 token 文件必须拒绝（此前 os.ReadFile 没有上限）；恰好 1 MiB 仍然合法。
func TestLoadTokenFileSizeLimit(t *testing.T) {
	ca := testCA(t)
	data, err := yaml.Marshal(TokenFile{Hub: "192.0.2.10:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)})
	if err != nil {
		t.Fatalf("failed to build test YAML: %v", err)
	}
	body := string(data)
	const limit = 1 << 20
	padTo := func(n int) string { return body + "#" + strings.Repeat("x", n-len(body)-2) + "\n" }
	path := filepath.Join(t.TempDir(), "token.yaml")

	writeTestFile(t, path, padTo(limit))
	if _, err := LoadTokenFile(path); err != nil {
		t.Fatalf("a token file of exactly the limit must still load: %v", err)
	}

	writeTestFile(t, path, padTo(limit+1))
	_, err = LoadTokenFile(path)
	if err == nil {
		t.Fatal("a token file larger than 1 MiB must be rejected")
	}
	if !strings.Contains(err.Error(), "1048576") {
		t.Errorf("the error should state the limit in bytes, got: %v", err)
	}
}
