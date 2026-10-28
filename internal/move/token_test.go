package move

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBootstrapTokenSecretName(t *testing.T) {
	cases := []struct {
		in, want, why string
	}{
		{"swog7m.ad54kq02c6zzpk2s", "bootstrap-token-swog7m", "正常 token"},
		{"  swog7m.ad54kq02c6zzpk2s\n", "bootstrap-token-swog7m", "两侧空白要容忍（kubeadm 输出带换行）"},
		{"", "", "空串"},
		{"swog7m", "", "没有点号，不是 token"},
		{"swog7m.ad54kq02c6zzpk2", "", "secret 段长度不对"},
		{"SWOG7M.ad54kq02c6zzpk2s", "", "大写不是合法 token：宁可不动手，也不能猜名字去删别的 Secret"},
		{"swog7m.ad54kq02c6zzpk2$", "", "非法字符"},
		{"a.b", "", "太短"},
	}
	for _, c := range cases {
		if got := bootstrapTokenSecretName(c.in); got != c.want {
			t.Errorf("bootstrapTokenSecretName(%q) = %q，想要 %q（%s）", c.in, got, c.want, c.why)
		}
	}
}

func TestRedactJoinToken(t *testing.T) {
	const tok = "swog7m.ad54kq02c6zzpk2s"
	in := "kubeadm join 192.168.3.31:6443 --token " + tok +
		" --discovery-token-ca-cert-hash sha256:aa --v=5"
	got := redactJoinToken(in)
	if strings.Contains(got, tok) {
		t.Errorf("明文 token 仍然在输出里：%s", got)
	}
	for _, want := range []string{"--token ****", "sha256:aa", "--v=5", "kubeadm join 192.168.3.31:6443"} {
		if !strings.Contains(got, want) {
			t.Errorf("遮罩后应保留 %q：%s", want, got)
		}
	}
	// 不含 --token 的输出必须原样返回，避免误伤普通报错信息。
	plain := "join --cri-socket unix:///run/containerd/containerd.sock"
	if got := redactJoinToken(plain); got != plain {
		t.Errorf("不含 --token 的输出不该被改动：%q", got)
	}
	// --token 没有值时不能死循环，也不能吞掉内容。
	if got := redactJoinToken("x --token"); got != "x --token" {
		t.Errorf("--token 无值时该原样返回：%q", got)
	}
	if got := redactJoinToken("--token a --token b"); strings.Contains(got, " a") || strings.Contains(got, " b") {
		t.Errorf("多个 --token 都要遮：%q", got)
	}
}

// TestJoinCommandEchoMasksToken 真跑一次脚本里的回显函数：这一行会进工具日志与日志采集，
// 明文 token 绝不能出现（README 承诺过“token 不进日志”）。
func TestJoinCommandEchoMasksToken(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("环境里没有 bash：跳过行为用例")
	}
	script, err := filepath.Abs(filepath.Join("scripts", NodeJoinScriptName))
	if err != nil {
		t.Fatalf("定位内嵌脚本失败: %v", err)
	}
	const tok = "swog7m.ad54kq02c6zzpk2s"
	harness := `exit() { :; }
source "$1" >/dev/null 2>&1 || true
JOIN_TOKEN="` + tok + `"
join_cmd_display join 192.168.3.31:6443 --token "$JOIN_TOKEN" --cri-socket unix:///run/containerd/containerd.sock --v=5
printf '\n'
JOIN_TOKEN=""
join_cmd_display join 192.168.3.31:6443 --cri-socket unix:///x
printf '\n'`
	cmd := exec.Command(bash, "-c", harness, "harness", script)
	cmd.Dir = t.TempDir() // 脚本顶层会 mkdir TOOLS_DIR/logs，别落在仓库里
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("harness 执行失败: %v\n%s", err, out)
	}
	got := string(out)
	if strings.Contains(got, tok) {
		t.Errorf("回显里出现了明文 token：%s", got)
	}
	if !strings.Contains(got, "--token ****") {
		t.Errorf("回显应把 token 遮成 ****：%s", got)
	}
	if !strings.Contains(got, "join 192.168.3.31:6443 --cri-socket unix:///x") {
		t.Errorf("JOIN_TOKEN 为空时必须原样输出（不能凭空插入 ****）：%s", got)
	}
}

// TestJoinEchoGoesThroughMask 锁住调用点：直接回显 ${args[*]} 就是把 token 写进日志。
func TestJoinEchoGoesThroughMask(t *testing.T) {
	body := shellFunc(t, "cmd_join")
	if strings.Contains(body, `info "kubeadm ${args[*]}"`) {
		t.Error("cmd_join 仍然直接回显完整 argv：明文 token 会进日志")
	}
	if !strings.Contains(body, "join_cmd_display") {
		t.Error("cmd_join 回显 kubeadm 命令时必须走 join_cmd_display")
	}
}
