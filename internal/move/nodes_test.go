package move

import (
	"strings"
	"testing"
)

// TestParseNodeList 锁定列表文件的"最朴素"格式：一行一个，注释与空行忽略，
// 空白/逗号分隔也容忍，重复项去掉但保持书写顺序。
func TestParseNodeList(t *testing.T) {
	data := `# 本次要搬的 GPU 节点
192.0.2.54          # 机架 A
192.0.2.55

gpu-06,192.0.2.57
  gpu-08  
192.0.2.54
`
	got, err := ParseNodeList([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.0.2.54", "192.0.2.55", "gpu-06", "192.0.2.57", "gpu-08"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("解析结果 = %v，期望 %v（顺序即执行顺序，重复项只保留第一次）", got, want)
	}
}

func TestParseNodeListRejectsBadToken(t *testing.T) {
	if _, err := ParseNodeList([]byte("192.0.2.54\ngpu-06=坏\n")); err == nil {
		t.Fatal("含非法字符的行必须报错（并指出第几行）")
	} else if !strings.Contains(err.Error(), "第 2 行") {
		t.Fatalf("报错应指出行号，实际: %v", err)
	}
}

func TestParseNodeListRejectsEmpty(t *testing.T) {
	for _, in := range []string{"", "\n\n", "# 只有注释\n"} {
		if _, err := ParseNodeList([]byte(in)); err == nil {
			t.Fatalf("空列表 %q 必须报错", in)
		}
	}
}
