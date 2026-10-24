package sshx

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// TestShellQuote 覆盖"拼命令"这一类 bug：jsonpath 里的引号/花括号、单引号、中文、空串。
func TestShellQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"simple", "simple"},
		{"", "''"},
		{"a b", "'a b'"},
		{`{.items[*].metadata.name}`, `'{.items[*].metadata.name}'`},
		{`jsonpath={.spec.ipam.podCIDRs}`, `'jsonpath={.spec.ipam.podCIDRs}'`},
		{`it's`, `'it'\''s'`},
		{"中文 参数", "'中文 参数'"},
		{`$HOME`, `'$HOME'`},
		{"a;rm -rf /", "'a;rm -rf /'"},
	}
	for _, c := range cases {
		if got := ShellQuote(c.in); got != c.want {
			t.Errorf("ShellQuote(%q) = %s，期望 %s", c.in, got, c.want)
		}
	}
}

func TestShellCmd(t *testing.T) {
	got := ShellCmd([]string{"kubectl", "get", "node", "n1", "-o", `jsonpath={.spec.podCIDR}`})
	want := `kubectl get node n1 -o 'jsonpath={.spec.podCIDR}'`
	if got != want {
		t.Fatalf("ShellCmd = %s，期望 %s", got, want)
	}
}

// TestKnownHostsLine 覆盖 22 与自定义端口的 host 写法（非 22 必须是 [host]:port）。
func TestKnownHostsLine(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if line := KnownHostsLine("1.2.3.4", 22, key); !strings.HasPrefix(line, "1.2.3.4 ssh-ed25519 ") {
		t.Fatalf("22 端口写法错误: %s", line)
	}
	if line := KnownHostsLine("1.2.3.4", 2222, key); !strings.HasPrefix(line, "[1.2.3.4]:2222 ssh-ed25519 ") {
		t.Fatalf("非 22 端口必须是 [host]:port: %s", line)
	}
}

// TestAppendKnownHostsCreatesFile 覆盖"首次使用自动建文件"的行为。
func TestAppendKnownHostsCreatesFile(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	key, _ := ssh.NewPublicKey(pub)
	path := t.TempDir() + "/sub/known_hosts"
	if err := AppendKnownHosts(path, "10.0.0.1", 22, key); err != nil {
		t.Fatalf("AppendKnownHosts: %v", err)
	}
	if err := AppendKnownHosts(path, "10.0.0.2", 22, key); err != nil {
		t.Fatalf("AppendKnownHosts(2): %v", err)
	}
	// 两行都应在文件里
	data, err := readAll(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(data, "ssh-ed25519") != 2 {
		t.Fatalf("应写入 2 行，实际:\n%s", data)
	}
}

func readAll(p string) (string, error) {
	b, err := os.ReadFile(p)
	return string(b), err
}

// TestLineMatchesHost 覆盖 known_hosts 的四种写法：明文、非 22 端口、哈希条目、注释。
func TestLineMatchesHost(t *testing.T) {
	// 真实格式（值取自实机，哈希 salt/hash 由测试自行生成）
	salt := []byte("0123456789abcdef")
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte("192.168.3.21"))
	hashed := "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" +
		base64.StdEncoding.EncodeToString(mac.Sum(nil))

	cases := []struct {
		line string
		host string
		port int
		want bool
	}{
		{"192.168.3.21 ssh-ed25519 AAAA", "192.168.3.21", 22, true},
		{"192.168.3.22 ssh-ed25519 AAAA", "192.168.3.21", 22, false},
		{"[192.168.3.21]:2222 ssh-ed25519 AAAA", "192.168.3.21", 2222, true},
		{"[192.168.3.21]:2222 ssh-ed25519 AAAA", "192.168.3.21", 22, false},
		{"# 192.168.3.21 ssh-ed25519 AAAA", "192.168.3.21", 22, false},
		{"", "192.168.3.21", 22, false},
		{"a.example,b.example ssh-ed25519 AAAA", "b.example", 22, true},
		{"!nope.example ssh-ed25519 AAAA", "nope.example", 22, false},
		{"@cert-authority *.example ssh-ed25519 AAAA", "x.example", 22, false},
		{"@revoked 192.168.3.21 ssh-ed25519 AAAA", "192.168.3.21", 22, true},
		{hashed + " ssh-ed25519 AAAA", "192.168.3.21", 22, true},
		{hashed + " ssh-ed25519 AAAA", "192.168.3.31", 22, false},
	}
	for _, c := range cases {
		if got := lineMatchesHost(c.line, c.host, c.port); got != c.want {
			t.Errorf("lineMatchesHost(%q, %s, %d) = %v，期望 %v", c.line, c.host, c.port, got, c.want)
		}
	}
}

// TestRemoveKnownHosts 覆盖"主机重装后换掉过期条目"这一真实场景（含哈希条目）。
func TestRemoveKnownHosts(t *testing.T) {
	salt := []byte("saltsaltsaltsalt")
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte("192.168.3.21"))
	staleLine := "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" +
		base64.StdEncoding.EncodeToString(mac.Sum(nil)) + " ssh-ed25519 STALE"

	path := t.TempDir() + "/known_hosts"
	content := "# 注释保留\n192.168.3.21 ssh-ed25519 PLAIN\n" + staleLine + "\n" +
		"192.168.3.54 ssh-ed25519 KEEP\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// 同一条主机既有明文又有哈希条目：两条都要删掉
	n, err := RemoveKnownHosts(path, "192.168.3.21", 22)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应删除 2 条（明文 + 哈希），实际 %d", n)
	}
	data, _ := readAll(path)
	if strings.Contains(data, "192.168.3.21") {
		t.Fatalf("过期条目未删净:\n%s", data)
	}
	if !strings.Contains(data, "# 注释保留") || !strings.Contains(data, "192.168.3.54") {
		t.Fatalf("不该动其它条目:\n%s", data)
	}
	// 幂等
	if n, err := RemoveKnownHosts(path, "192.168.3.21", 22); err != nil || n != 0 {
		t.Fatalf("重复删除应为 0 条且不报错，实际 n=%d err=%v", n, err)
	}
	// 文件不存在不报错
	if n, err := RemoveKnownHosts(t.TempDir()+"/none", "1.2.3.4", 22); err != nil || n != 0 {
		t.Fatalf("文件不存在应返回 0/nil，实际 n=%d err=%v", n, err)
	}
}
