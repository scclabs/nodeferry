package schedule

import (
	"strings"
	"testing"
)

func parseList(t *testing.T, content string) ([]string, error) {
	t.Helper()
	return ParseNodeList(strings.NewReader(content))
}

func TestParseNodeListOneNamePerLine(t *testing.T) {
	got, err := parseList(t, "# 测试环境 maas 节点\n\ng0007\n  g0008  \n")
	if err != nil {
		t.Fatalf("valid list should parse: %v", err)
	}
	if len(got) != 2 || got[0] != "g0007" || got[1] != "g0008" {
		t.Fatalf("got %v, want [g0007 g0008]（注释、空行、首尾空白应被忽略）", got)
	}
}

func TestParseNodeListRejectsTwoNamesOnOneLine(t *testing.T) {
	if _, err := parseList(t, "g0007 g0008\n"); err == nil {
		t.Fatal("two names on one line must be rejected, not guessed")
	}
}

func TestParseNodeListRejectsInvalidNames(t *testing.T) {
	for _, bad := range []string{
		"G0007",                 // 大写
		"-g0007",                // 以 - 开头
		"g0007-",                // 以 - 结尾
		"g_0007",                // 非法字符
		"192.168.3.21",          // 写成 IP 不是节点名
		strings.Repeat("a", 64), // 超长
	} {
		if _, err := parseList(t, bad+"\n"); err == nil {
			t.Errorf("name %q must be rejected", bad)
		}
	}
}

func TestParseNodeListRejectsDuplicates(t *testing.T) {
	if _, err := parseList(t, "g0007\ng0008\ng0007\n"); err == nil {
		t.Fatal("duplicate name must be rejected")
	}
}

// 空清单必须报错：否则调度会静默地"什么都不做"。
func TestParseNodeListRejectsEmpty(t *testing.T) {
	for _, content := range []string{"", "# 只有注释\n\n"} {
		if _, err := parseList(t, content); err == nil {
			t.Errorf("empty list %q must be rejected", content)
		}
	}
}

func TestParseNodeListAcceptsMaxLength(t *testing.T) {
	name := strings.Repeat("a", 63)
	if _, err := parseList(t, name+"\n"); err != nil {
		t.Fatalf("63-character name is the limit and must be accepted: %v", err)
	}
}
