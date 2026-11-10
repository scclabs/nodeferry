package move

import (
	"strings"
	"testing"
)

// TestHasTildePrefix 锁住"什么算需要远端展开"：只有开头的 `~`。
func TestHasTildePrefix(t *testing.T) {
	cases := map[string]bool{
		"~":                      true,
		"~/.nodeferry/tools":     true,
		"/root/.nodeferry/tools": false,
		"/root/~/tools":          false, // 中间的 `~` 是普通字符，shell 也不展开
		"~root/.nodeferry/tools": false, // `~user` 形式不支持：那是另一套语义，不猜
		"":                       false,
		".nodeferry/tools":       false, // 相对路径在配置校验阶段就会被拒绝
	}
	for in, want := range cases {
		if got := hasTildePrefix(in); got != want {
			t.Errorf("hasTildePrefix(%q) = %v，期望 %v", in, got, want)
		}
	}
}

// TestResolveToolsDir 是这个改动的核心：`~` 必须按**远端**主目录展开，而不是本地的。
func TestResolveToolsDir(t *testing.T) {
	ok := []struct {
		configured, home, want string
	}{
		{"~/.nodeferry/tools", "/root", "/root/.nodeferry/tools"},
		{"~/.nodeferry/tools", "/home/deploy", "/home/deploy/.nodeferry/tools"},
		{"~/.nodeferry/tools", "/home/deploy/\n", "/home/deploy/.nodeferry/tools"}, // ssh 输出带换行
		{"~/.nodeferry/tools", "/home/deploy/", "/home/deploy/.nodeferry/tools"},   // home 末尾带斜杠
		{"~", "/root", "/root"},
		// 绝对路径不受远端 $HOME 影响：老配置（例如 /root/tools）原样保留。
		{"/srv/nodeferry", "/home/deploy", "/srv/nodeferry"},
	}
	for _, c := range ok {
		got, err := resolveToolsDir(c.configured, c.home)
		if err != nil {
			t.Errorf("resolveToolsDir(%q, %q) 报错: %v", c.configured, c.home, err)
			continue
		}
		if got != c.want {
			t.Errorf("resolveToolsDir(%q, %q) = %q，期望 %q", c.configured, c.home, got, c.want)
		}
	}

	// 远端 $HOME 不可用（空 / 相对 / 只有空白）时绝不放行：放行会建出一个名字叫 `~` 的目录。
	for _, home := range []string{"", "   ", "relative/home", "~"} {
		if got, err := resolveToolsDir("~/.nodeferry/tools", home); err == nil {
			t.Errorf("远端 $HOME=%q 时应报错，实际得到 %q", home, got)
		}
	}
}

// TestResolveToolsDirErrorNamesBothSides：报错要把"配置值"和"远端给的主目录"都说出来，
// 否则运维只看到一句"主目录不可用"，不知道该改配置还是该查 ssh。
func TestResolveToolsDirErrorNamesBothSides(t *testing.T) {
	_, err := resolveToolsDir("~/.nodeferry/tools", "")
	if err == nil {
		t.Fatal("空 $HOME 应当报错")
	}
	msg := err.Error()
	for _, want := range []string{"~/.nodeferry/tools", "主目录"} {
		if !strings.Contains(msg, want) {
			t.Errorf("错误信息里应包含 %q，实际：%s", want, msg)
		}
	}
}
