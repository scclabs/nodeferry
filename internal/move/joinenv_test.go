package move

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestJoinEnvRemotePath：落点按**节点**命名，工具重启/重跑覆盖同一个文件，不在控制面上留凭据。
func TestJoinEnvRemotePath(t *testing.T) {
	cases := []struct {
		toolsDir, node, want string
	}{
		{"/root/tools", "g0008", "/root/tools/join-env-g0008.sh"},
		{"/root/tools/", "g0008", "/root/tools/join-env-g0008.sh"},
		{"/root/.nodeferry/tools", "g0008", "/root/.nodeferry/tools/join-env-g0008.sh"},
		{"/opt/nodeferry", "mn-10-243-224-8", "/opt/nodeferry/join-env-mn-10-243-224-8.sh"},
	}
	for _, c := range cases {
		if got := joinEnvRemotePath(c.toolsDir, c.node); got != c.want {
			t.Errorf("joinEnvRemotePath(%q, %q) = %q，期望 %q", c.toolsDir, c.node, got, c.want)
		}
	}
}

// TestJoinEnvWriteScriptCreatesToolsDir 锁住真机上踩到的那个坑。
//
// 目标-prep 在目标控制面上写 join-env 时，**必须先建目录**：工具只在节点上建过 toolsDir
// （下放节点脚本时），控制面上不一定存在。直接 `cat > /root/tools/join-env-X.sh` 在没建过
// 目录的控制面上会失败，报错是
//
//	bash: line 1: /root/tools/join-env-g0008.sh: No such file or directory
//
// ——读起来像"文件写不进去"，真因却是"目录不存在"；这一步失败会让整次搬运停在 target-prep。
func TestJoinEnvWriteScriptCreatesToolsDir(t *testing.T) {
	path := joinEnvRemotePath("/root/tools", "g0008")
	script := joinEnvWriteScript(path)

	mk := strings.Index(script, "mkdir -p /root/tools")
	if mk < 0 {
		t.Fatalf("写 join-env 前必须先建 toolsDir，实际脚本：%s", script)
	}
	if redirect := strings.Index(script, "cat > "+path); redirect < 0 || mk > redirect {
		t.Errorf("mkdir 必须发生在重定向之前：%s", script)
	}
	for _, want := range []string{"umask 077", "chmod 600 " + path, "sha256sum " + path} {
		if !strings.Contains(script, want) {
			t.Errorf("脚本里应包含 %q，实际：%s", want, script)
		}
	}
	// umask 07 要在 mkdir 之前生效，否则目录可能是 0755——里面是明文 bootstrap token。
	if strings.Index(script, "umask") > mk {
		t.Errorf("umask 必须先于 mkdir（目录权限 0700）：%s", script)
	}
}

// TestJoinEnvWriteScriptQuotesPaths：toolsDir 来自配置，可能带空格等字符；拼进 shell 必须引号包住。
func TestJoinEnvWriteScriptQuotesPaths(t *testing.T) {
	script := joinEnvWriteScript(joinEnvRemotePath("/opt/my tools", "g0008"))
	if !strings.Contains(script, "mkdir -p '/opt/my tools'") {
		t.Errorf("带空格的 toolsDir 必须被引号包住：%s", script)
	}
}

// TestJoinEnvWriteLandsUnderResolvedHome 是这个改动的端到端验证（用本地 bash 代远端）：
//
// 配置里写的是 `~/.nodeferry/tools`，而 `~` 只能由远端展开（见 toolsdir.go）。把展开结果接上
// joinEnvWriteScript 真跑一遍，才能证明“展开 → 拼命令 → 建目录 → 落凭据”这条链是通的：
// 目录 0700、文件 0600、内容正确，而且不会留下一堆名字叫 `~` 的目录。
func TestJoinEnvWriteLandsUnderResolvedHome(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("没有 bash，跳过端到端验证")
	}
	// macOS 自带的是 shasum：缺 sha256sum 时给测试用的 PATH 塞一个同名壳，
	// 不让“本机缺命令”变成假失败。
	pathEnv := os.Getenv("PATH")
	if _, err := exec.LookPath("sha256sum"); err != nil {
		shimDir := t.TempDir()
		shim := []byte("#!/bin/sh\nexec shasum -a 256 \"$@\"\n")
		if err := os.WriteFile(filepath.Join(shimDir, "sha256sum"), shim, 0o755); err != nil {
			t.Fatalf("准备 sha256sum 替身失败: %v", err)
		}
		pathEnv = shimDir + string(os.PathListSeparator) + pathEnv
	}

	home := t.TempDir()
	resolved, err := resolveToolsDir("~/.nodeferry/tools", home)
	if err != nil {
		t.Fatalf("resolveToolsDir: %v", err)
	}
	path := joinEnvRemotePath(resolved, "g0008")

	cmd := exec.Command(bash, "-c", joinEnvWriteScript(path))
	cmd.Stdin = strings.NewReader("JOIN_TOKEN=abc\n")
	cmd.Env = append(os.Environ(), "PATH="+pathEnv)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("写 join-env 失败: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) == "" {
		t.Error("脚本应回显 sha256（调用方用它做校验）")
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("join-env 没落到展开后的路径 %s: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("join-env 权限 = %o，期望 600（里面是明文 token）", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("工作目录不存在: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("工作目录权限 = %o，期望 700", perm)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "JOIN_TOKEN=abc\n" {
		t.Errorf("join-env 内容不对: %q (%v)", data, err)
	}
	// `~` 绝不能被当成目录名：HOME 下不该出现字面量 `~`。
	if _, err := os.Stat(filepath.Join(home, "~")); err == nil {
		t.Error("不该建出名字叫 `~` 的目录：说明配置值没展开就被拼进了命令")
	}
}
