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
		t.Fatalf("NewToken 失败: %v", err)
	}
	second, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken 失败: %v", err)
	}
	if first.Equal(second) {
		t.Fatal("两次 NewToken 结果相同，随机性有问题")
	}
	if first.ID == second.ID {
		t.Fatal("两次 NewToken 的 ID 相同")
	}
	if first.Secret == second.Secret {
		t.Fatal("两次 NewToken 的 Secret 相同")
	}

	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, tok := range []Token{first, second} {
		if !hex32.MatchString(tok.ID) {
			t.Errorf("token 的 ID 应是 32 位小写 hex，实际 %q", tok.ID)
		}
		if !hex32.MatchString(tok.Secret) {
			t.Errorf("token 的 Secret 应是 32 位小写 hex，实际 %q", tok.Secret)
		}
		back, err := ParseToken(tok.String())
		if err != nil {
			t.Fatalf("ParseToken(%q) 失败: %v", tok.String(), err)
		}
		if !back.Equal(tok) {
			t.Errorf("String/ParseToken 往返后不一致：%+v vs %+v", back, tok)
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
		{"正常", id + "." + secret, Token{ID: id, Secret: secret}, false},
		{"大写 hex 规范化成小写", strings.ToUpper(id) + "." + strings.ToUpper(secret), Token{ID: id, Secret: secret}, false},
		{"缺少两段", id, Token{}, true},
		{"缺 secret（末尾有点）", id + ".", Token{}, true},
		{"缺 id（开头有点）", "." + secret, Token{}, true},
		{"多余段", id + "." + secret + ".extra", Token{}, true},
		{"id 长度不对", id[:31] + "." + secret, Token{}, true},
		{"secret 长度不对", id + "." + secret[:31], Token{}, true},
		{"id 不是 hex", "0123456789abcdef0123456789abcdeg." + secret, Token{}, true},
		{"secret 不是 hex", id + ".0123456789abcdef0123456789abcdeg", Token{}, true},
		{"空串", "", Token{}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseToken(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseToken(%q) 应当报错，却返回 %+v", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseToken(%q) 应当通过，却报错: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ParseToken(%q) = %+v，期望 %+v", tc.in, got, tc.want)
			}
		})
	}
}

// TestTokenEqual 覆盖"只有 Secret 不同"这种最容易被 == 写错的情形。
func TestTokenEqual(t *testing.T) {
	base, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken 失败: %v", err)
	}
	other, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken 失败: %v", err)
	}

	cases := []struct {
		name string
		a, b Token
		want bool
	}{
		{"同一枚", base, base, true},
		{"ID 与 Secret 都不同", base, other, false},
		{"只有 Secret 不同", Token{ID: base.ID, Secret: other.Secret}, base, false},
		{"只有 ID 不同", Token{ID: other.ID, Secret: base.Secret}, base, false},
		{"零值与零值", Token{}, Token{}, true},
		{"零值与真 token", Token{}, base, false},
		{"长度不同也不 panic", Token{ID: "abc", Secret: "def"}, base, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.a.Equal(tc.b); got != tc.want {
				t.Errorf("Equal = %v，期望 %v", got, tc.want)
			}
			// Equal 必须是对称的：只有一侧比较的实现会在准入/自检两侧出现不一致。
			if got := tc.b.Equal(tc.a); got != tc.want {
				t.Errorf("反向 Equal = %v，期望 %v", got, tc.want)
			}
		})
	}
}

// TestTokenFileSaveLoadRoundTrip 覆盖 Save → LoadTokenFile 往返与文件权限。
func TestTokenFileSaveLoadRoundTrip(t *testing.T) {
	ca := testCA(t)
	tok, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken 失败: %v", err)
	}
	fp, err := Fingerprint(ca.CertPEM)
	if err != nil {
		t.Fatalf("计算 CA 指纹失败: %v", err)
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
		t.Fatalf("Save 失败: %v", err)
	}

	got, err := LoadTokenFile(path)
	if err != nil {
		t.Fatalf("LoadTokenFile 失败: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("往返后内容不一致：\n得到 %+v\n期望 %+v", got, want)
	}

	if runtime.GOOS == "windows" {
		t.Log("windows 上不校验 unix 权限位")
		return
	}
	// 文件里有 token 与信任锚：0600 是安全要求而不是风格问题。
	assertPerm(t, path, 0o600, "token 文件")
	assertPerm(t, dir, 0o700, "token 文件目录")
}

// TestTokenFileSaveOverwrites 证明重复投放（重新入网拿新 token）能覆盖旧文件，而不是失败。
func TestTokenFileSaveOverwrites(t *testing.T) {
	ca := testCA(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "token.yaml")

	first := TokenFile{Hub: "192.0.2.10:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)}
	if err := first.Save(path); err != nil {
		t.Fatalf("首次 Save 失败: %v", err)
	}
	second := TokenFile{Hub: "192.0.2.11:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)}
	if err := second.Save(path); err != nil {
		t.Fatalf("覆盖式 Save 失败: %v", err)
	}

	got, err := LoadTokenFile(path)
	if err != nil {
		t.Fatalf("LoadTokenFile 失败: %v", err)
	}
	if got.Hub != second.Hub {
		t.Errorf("覆盖后 hub = %q，期望 %q", got.Hub, second.Hub)
	}
}

// TestParseTokenFileRejectsUnknownKey 是"写错的键必须报错而不是被忽略"这条要求的正面用例。
func TestParseTokenFileRejectsUnknownKey(t *testing.T) {
	ca := testCA(t)
	good := TokenFile{Hub: "192.0.2.10:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)}
	data, err := yaml.Marshal(good)
	if err != nil {
		t.Fatalf("构造测试 YAML 失败: %v", err)
	}

	if _, err := ParseTokenFile(data); err != nil {
		t.Fatalf("正常内容不应报错: %v", err)
	}

	// 典型笔误：把 caCert 写成 caCrt。
	bad := strings.Replace(string(data), "caCert:", "caCrt:", 1)
	_, err = ParseTokenFile([]byte(bad))
	if err == nil {
		t.Fatal("未知键 caCrt 必须报错（静默忽略会得到一个没有信任锚的 TokenFile）")
	}
	if !strings.Contains(err.Error(), "caCrt") {
		t.Errorf("错误信息里应点名未知键；实际: %v", err)
	}

	if _, err := ParseTokenFile(nil); err == nil {
		t.Error("空文件必须报错")
	}
}

// TestValidate 覆盖每一个必须拒绝的原因，外加一个正常用例。
func TestValidate(t *testing.T) {
	ca := testCA(t)
	caPEM := string(ca.CertPEM)
	fp, err := Fingerprint(ca.CertPEM)
	if err != nil {
		t.Fatalf("计算 CA 指纹失败: %v", err)
	}
	valid := mustTokenString(t)

	cases := []struct {
		name    string
		tf      TokenFile
		wantErr bool
	}{
		{"全部合法", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM}, false},
		{"带一致指纹", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM, CAFingerprint: fp}, false},
		{"指纹大小写不同也算一致", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM, CAFingerprint: strings.ToUpper(fp)}, false},
		{"带预登记 machineId", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM, MachineID: testMachineID}, false},
		{"hub 为空", TokenFile{Hub: "", Token: valid, CACertPEM: caPEM}, true},
		{"hub 只有空白", TokenFile{Hub: "   ", Token: valid, CACertPEM: caPEM}, true},
		{"token 非法", TokenFile{Hub: "192.0.2.10:27443", Token: "not-a-token", CACertPEM: caPEM}, true},
		{"token 为空", TokenFile{Hub: "192.0.2.10:27443", Token: "", CACertPEM: caPEM}, true},
		{"caCert 不是证书", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: "这不是 PEM 证书"}, true},
		{"caCert 为空", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: ""}, true},
		{"指纹与 caCert 不一致", TokenFile{Hub: "192.0.2.10:27443", Token: valid, CACertPEM: caPEM, CAFingerprint: strings.Repeat("ab", 32)}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.tf.Validate()
			if tc.wantErr && err == nil {
				t.Fatal("应当报错，却通过了")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("应当通过，却报错: %v", err)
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
		t.Fatal("指纹不一致必须报错")
	}
	msg := err.Error()
	if !strings.Contains(msg, wrong) {
		t.Errorf("错误信息里应包含文件里写的指纹 %q；实际: %s", wrong, msg)
	}
	want, err := Fingerprint(ca.CertPEM)
	if err != nil {
		t.Fatalf("计算 CA 指纹失败: %v", err)
	}
	if !strings.Contains(msg, want) {
		t.Errorf("错误信息里应包含实算指纹 %q；实际: %s", want, msg)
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
		t.Fatal("内容不完整的 token 文件必须加载失败")
	}
	if _, err := LoadTokenFile(filepath.Join(dir, "不存在.yaml")); err == nil {
		t.Fatal("文件缺失必须报错")
	}
}

// TestSaveTokenFileDirCreated 证明 Save 会自己建目录（投放脚本常把文件写进还不存在的目录）。
func TestSaveTokenFileDirCreated(t *testing.T) {
	ca := testCA(t)
	path := filepath.Join(t.TempDir(), "a", "b", "token.yaml")
	tf := TokenFile{Hub: "192.0.2.10:27443", Token: mustTokenString(t), CACertPEM: string(ca.CertPEM)}

	if err := tf.Save(path); err != nil {
		t.Fatalf("Save 应自动建目录，却失败: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("文件没写出来: %v", err)
	}
	// 落盘后不应留下临时文件（凭据残留比普通垃圾危险）。
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("读目录失败: %v", err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("目录里应只有 token 文件，实际还有: %v", names)
	}
}

// mustTokenString 造一枚测试 token 的字符串形态。
func mustTokenString(t *testing.T) string {
	t.Helper()
	tok, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken 失败: %v", err)
	}
	return tok.String()
}
