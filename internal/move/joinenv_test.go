package move

import (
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
