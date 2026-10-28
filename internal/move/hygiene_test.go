package move

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCleanupPluginResidueKeepsKubeletOwn 用真 bash 跑一次插件残留清理。
//
// 为什么必须清：kubelet 的 plugin watcher 会去 dial plugins_registry 下的每个 socket。旧集群的
// 驱动随容器一起被清掉后，那个 socket 就成了没人监听的死文件，kubelet 一直连接失败 + 退避重试
// （真机上 maas 留下的 nfs.csi.k8s.io-reg.sock 就这样刷了几个小时，把“kubelet 近期报错”顶成 WARN）。
// 为什么必须留：plugins/kubernetes.io 是 kubelet 自己的目录（含 CSI 卷挂载记账），删了会伤到挂载状态。
func TestCleanupPluginResidueKeepsKubeletOwn(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("环境里没有 bash：跳过行为用例")
	}
	script, err := filepath.Abs(filepath.Join("scripts", NodeJoinScriptName))
	if err != nil {
		t.Fatalf("定位内嵌脚本失败: %v", err)
	}
	// 用短路径建 socket：macOS 的 sun_path 上限 104 字节，t.TempDir() 落在 /var/folders 下会超。
	root, err := os.MkdirTemp("/tmp", "nfhy-")
	if err != nil {
		t.Skipf("建不了临时目录做 socket 用例: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	reg := filepath.Join(root, "plugins_registry")
	driver := filepath.Join(root, "plugins", "csi-nfsplugin")
	kubeletOwn := filepath.Join(root, "plugins", "kubernetes.io", "csi")
	for _, d := range []string{reg, driver, kubeletOwn} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("造目录失败: %v", err)
		}
	}
	// 真的造一个 unix socket：判据是 -S，普通文件代替不了它。
	sock := filepath.Join(reg, "nfs.csi.k8s.io-reg.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("造 socket 失败: %v", err)
	}
	l.SetUnlinkOnClose(false) // 关掉监听但把文件留在原地：正是“死 socket”的样子
	if err := l.Close(); err != nil {
		t.Fatalf("关闭 socket 失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(reg, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("造普通文件失败: %v", err)
	}

	harness := `exit() { :; }
source "$1" >/dev/null 2>&1 || true
cleanup_plugin_residue >/dev/null 2>&1
printf 'PASS1 sock=%s keep=%s driver=%s own=%s\n' \
  "$([[ -e "$KUBELET_DIR/plugins_registry/nfs.csi.k8s.io-reg.sock" ]] && echo yes || echo no)" \
  "$([[ -e "$KUBELET_DIR/plugins_registry/keep.txt" ]] && echo yes || echo no)" \
  "$([[ -d "$KUBELET_DIR/plugins/csi-nfsplugin" ]] && echo yes || echo no)" \
  "$([[ -d "$KUBELET_DIR/plugins/kubernetes.io/csi" ]] && echo yes || echo no)"
cleanup_plugin_residue >/dev/null 2>&1; printf 'PASS2 rc=%d\n' "$?"`
	cmd := exec.Command(bash, "-c", harness, "harness", script)
	// 在临时目录里 source：脚本顶层会 mkdir TOOLS_DIR/logs，别落在仓库里。
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "KUBELET_DIR="+root)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("harness 执行失败: %v\n%s", err, out)
	}
	got := string(out)
	if !strings.Contains(got, "PASS1 sock=no keep=yes driver=no own=yes") {
		t.Errorf("该删的死 socket 没删、或清过头（普通文件与 kubernetes.io 必须留）。实际：%s", got)
	}
	if !strings.Contains(got, "PASS2 rc=0") {
		t.Errorf("重复执行必须幂等：旧集群已清干净时不该报错。实际：%s", got)
	}
}

// TestHygieneCallsPluginCleanup 锁住“hygiene 真的会清插件残留”：写成没人调用的函数等于没修。
func TestHygieneCallsPluginCleanup(t *testing.T) {
	if !strings.Contains(shellFunc(t, "runtime_hygiene"), "cleanup_plugin_residue") {
		t.Error("runtime_hygiene 必须调用 cleanup_plugin_residue，否则旧集群的插件残留永远不清")
	}
	body := shellFunc(t, "cleanup_plugin_residue")
	if !strings.Contains(body, `"kubernetes.io"`) {
		t.Error("必须显式跳过 kubernetes.io：那是 kubelet 自己的目录（含 CSI 卷挂载记账）")
	}
	if !strings.Contains(body, `"$pr"/*.sock`) || !strings.Contains(body, "rm -f") {
		t.Error("必须删掉 plugins_registry 下的死 socket——kubelet 正是对着它们重试")
	}
}
