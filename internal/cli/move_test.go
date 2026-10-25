package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNodeInputRejectedBeforeConfigLoad：节点输入的错误必须发生在加载配置之前，
// 否则用户会看到"还没有配置任何集群"，而不是"你没给节点"。
func TestNodeInputRejectedBeforeConfigLoad(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"什么都没给", []string{"move", "--to", "cluster-b"}, "--node"},
		{"两种输入同时给", []string{"move", "--node", "192.0.2.54", "--nodes", "nodes.txt", "--to", "cluster-b"}, "二选一"},
		{"--node 给了两次", []string{"move", "--node", "192.0.2.54", "--node", "192.0.2.55", "--to", "cluster-b"}, "只能给一次"},
		{"--node 为空", []string{"move", "--node", "", "--to", "cluster-b"}, "不能为空"},
		{"列表文件不存在", []string{"move", "--nodes", "/nonexistent/nodes.txt", "--to", "cluster-b"}, "读取节点列表"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := NewApp().NewRootCmd()
			root.SetArgs(c.args)
			err := root.Execute()
			if err == nil {
				t.Fatal("应当报错")
			}
			if !isUsageErr(err) {
				t.Fatalf("应当是用法错误（退出码 2），实际 %v", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("报错应含 %q，实际 %v", c.want, err)
			}
			if strings.Contains(err.Error(), "还没有配置任何集群") {
				t.Fatalf("不该走到配置加载之后：%v", err)
			}
		})
	}
}

// TestStatusAlsoAcceptsNodeList：status 与 move 用同一套输入规则（单台剖面 / 多台汇总）。
func TestStatusAlsoAcceptsNodeList(t *testing.T) {
	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "status"})
	err := root.Execute()
	if err == nil || !isUsageErr(err) {
		t.Fatalf("status 不给节点应当是用法错误，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "nodes") {
		t.Fatalf("报错要提到 --nodes：%v", err)
	}
}

// TestNodesFileIsRead：列表文件的内容决定节点集合（空列表是用法错误，不静默当成"没有节点"而空跑）。
func TestNodesFileIsRead(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "nodes.txt")
	if err := os.WriteFile(list, []byte("# 本次批量\n192.0.2.54\n192.0.2.55\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--nodes", list, "--to", "cluster-b"})
	err := root.Execute()
	// 走到配置加载（没有配置 → 还没有配置任何集群）：说明列表被读进来了，报错不再是用法错误。
	if err == nil || isUsageErr(err) {
		t.Fatalf("读得到列表时应继续往下走（此处会因缺少配置而失败），实际 %v", err)
	}
	if !strings.Contains(err.Error(), "还没有配置任何集群") {
		t.Fatalf("期望走到配置检查，实际 %v", err)
	}

	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(empty, []byte("\n# 全是注释\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--nodes", empty, "--to", "cluster-b"})
	if err := root.Execute(); err == nil || !isUsageErr(err) {
		t.Fatalf("空列表应当是用法错误，实际 %v", err)
	}
}

// TestDisplayWidthAlignment：表格靠显示宽度对齐（中文占 2 列），否则列会歪。
func TestDisplayWidthAlignment(t *testing.T) {
	if got := displayWidth("节点"); got != 4 {
		t.Fatalf("displayWidth(节点) = %d，期望 4", got)
	}
	if got := displayWidth("abc"); got != 3 {
		t.Fatalf("displayWidth(abc) = %d，期望 3", got)
	}
	if got := pad("节点", 6); got != "节点  " {
		t.Fatalf("pad(节点,6) = %q", got)
	}
	if got := truncate("abcdef", 3); got != "ab…" {
		t.Fatalf("truncate(abcdef,3) = %q", got)
	}
	if got := truncate("换行\n也被压成一行", 40); strings.Contains(got, "\n") {
		t.Fatalf("表格里的自由文本不能带换行: %q", got)
	}
	var buf bytes.Buffer
	writeTable(&buf, []string{"节点", "结果"}, [][]string{{"192.0.2.54", "成功"}, {"gpu-06", "失败"}})
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("表应有表头 + 2 行，实际:\n%s", buf.String())
	}
	// 第二列（结果）在两行数据里必须从同一列开始
	if strings.Index(lines[1], "成功") != strings.Index(lines[2], "失败") {
		t.Fatalf("列没有对齐:\n%s", buf.String())
	}
	if strings.HasSuffix(lines[1], " ") {
		t.Fatalf("行尾不该有多余空格: %q", lines[1])
	}
}
