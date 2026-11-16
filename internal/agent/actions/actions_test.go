package actions

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/nodeio"
)

// fakeNode 是一台"规定的"节点：真实临时文件系统 + 命令表。
//
// 与 nodefacts 的测试用同一套姿势：动作与采集必须看到同一棵树、同一串命令，
// 否则测试通过只能说明"假实现之间自洽"。
type fakeNode struct {
	t     *testing.T
	root  string
	cmds  map[string]string
	paths map[string]string
	// runFunc 是"同一命令按次数给出不同结果"的替身（第三个返回值报告是否接管这条命令）。
	// 命令表 cmds 只能表达"每次都一样"，而"第一次连不上、第二次连上"这类行为要靠它。
	runFunc func(line string) (string, error, bool)
}

func newFakeNode(t *testing.T) *fakeNode {
	t.Helper()
	// 规范化根目录：Path() 是字符串前缀拼接，macOS 上 /var → /private/var 会让
	// 去前缀的断言出现"偶尔带前缀"的假失败。
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp root: %v", err)
	}
	n := &fakeNode{t: t, root: root, cmds: map[string]string{}, paths: map[string]string{}}
	// 版本类命令预登记成"支持区间内的健康节点"：kubelet 版本读不到是**硬失败**
	//（见 internal/gate/versions.go），而"任何值得搬的节点上都装着 kubelet"是现实前提。
	// 需要造"读不到版本"现场的测试显式覆盖这两条即可。
	n.cmd("kubelet --version", "Kubernetes v1.36.4")
	n.cmd("containerd --version", "containerd github.com/containerd/containerd/v2 2.1.4 8e2b0f0")
	return n
}

// cmd 登记一条命令的输出（key 是完整命令行，如 "df -Pm /"）。
func (n *fakeNode) cmd(line, out string) { n.cmds[line] = out }

func (n *fakeNode) hasPath(name, path string) { n.paths[name] = path }

func (n *fakeNode) write(path, content string) {
	n.t.Helper()
	env := n.node()
	if err := env.WriteFile(path, []byte(content), 0o644); err != nil {
		n.t.Fatalf("set up fixture failed: %v", err)
	}
}

func (n *fakeNode) node() *nodeio.Env {
	env := &nodeio.Env{Env: &nodefacts.Env{
		Root: n.root,
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			line := strings.TrimSpace(name + " " + strings.Join(args, " "))
			if n.runFunc != nil {
				if out, err, handled := n.runFunc(line); handled {
					return out, err
				}
			}
			out, ok := n.cmds[line]
			if !ok {
				// 未登记的命令返回"命令不存在"，与真实节点上没装那个工具同形；
				// 漏登记会表现为某个字段为空，比 panic 更容易在断言里被发现。
				return "", &execNotFound{name: name}
			}
			return out, nil
		},
		LookPath: func(name string) (string, error) {
			if p, ok := n.paths[name]; ok {
				return p, nil
			}
			return "", &execNotFound{name: name}
		},
	}}
	// 两个跑命令的接缝指向同一份假命令表：动作侧有的命令只要 stdout、有的（kubeadm）
	// 要连 stderr 一起收，测试里必须都走这张表，否则会去 exec 真程序。
	env.CaptureRun = env.Run
	return env
}

type execNotFound struct{ name string }

func (e *execNotFound) Error() string { return "executable file not found in $PATH: " + e.name }

func TestFactsActionCollectsFromNode(t *testing.T) {
	node := newFakeNode(t)
	node.cmd("hostname", "gpu-a1\n")
	node.cmd("systemctl is-active kubelet", "inactive\n")
	node.cmd("df -Pm /", "Filesystem 1M-blocks Used Available Capacity Mounted on\n/dev/sda1 200000 100000 96000 52% /\n")
	node.cmd("du -sm /var/lib/nodeferry/tools/staging", "1234\t/var/lib/nodeferry/tools/staging\n")
	node.write("/etc/kubernetes/kubelet.conf", "server: https://localhost:6443\n")
	node.hasPath("nvidia-smi", "/usr/bin/nvidia-smi")

	facts, err := Facts(context.Background(), Deps{Node: node.node(), Host: "192.0.2.31", ToolsDir: "/var/lib/nodeferry/tools"})
	if err != nil {
		t.Fatalf("facts action should not fail: %v", err)
	}
	if facts.Host != "192.0.2.31" || facts.Hostname != "gpu-a1" {
		t.Fatalf("Host/Hostname wrong: %+v", facts)
	}
	if facts.KubeletState != "inactive" {
		t.Fatalf("KubeletState should come from systemctl output, got %q", facts.KubeletState)
	}
	if facts.DiskFreeMB != 96000 || facts.StagingMB != 1234 {
		t.Fatalf("disk facts wrong: free=%d staging=%d", facts.DiskFreeMB, facts.StagingMB)
	}
	if !facts.KubeletConf {
		t.Fatal("kubelet.conf exists, should be recorded as in place")
	}
	if facts.KubeletServer != "https://localhost:6443" {
		t.Fatalf("KubeletServer wrong: %q", facts.KubeletServer)
	}
	// 未登记的命令等同于"工具不存在"：不能把它当成"已就绪"。
	if facts.Env.ContainerdActive {
		t.Fatal("systemctl is-active containerd not registered, must not be reported as active")
	}
	if facts.GPU.NvidiaSMI != "/usr/bin/nvidia-smi" {
		t.Fatalf("NvidiaSMI should use the injected LookPath table, got %q", facts.GPU.NvidiaSMI)
	}
	if facts.Env.ProxyImageLocal != "" {
		t.Fatal("without a proxy manifest ProxyImageLocal should be empty (not unknown, not 0)")
	}
}

func TestFactsActionRejectsUnresolvedToolsDir(t *testing.T) {
	node := newFakeNode(t)
	// 未展开的 ~ 必须被拦：`du -sm '~/...'` 只是量不到目录，那种静默 0 会让人以为磁盘没被占。
	_, err := Facts(context.Background(), Deps{Node: node.node(), Host: "192.0.2.31", ToolsDir: "~/.nodeferry/tools"})
	if err == nil || !strings.Contains(err.Error(), "~") {
		t.Fatalf("ToolsDir containing an unexpanded ~ must error and state the reason, got: %v", err)
	}
}
