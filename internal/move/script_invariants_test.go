package move

import (
	"regexp"
	"strings"
	"testing"
)

// ignorePreflightWant 是 join 时需要忽略的 preflight 错误名。
//
// 为什么要用测试锁住它：这些名字是 kubeadm 在运行时**由路径拼出来的**
// （`DirAvailable--<dir>`、`FileAvailable--<path>`、`Port-<port>`），上游从没承诺它们是稳定 API。
// 我们的流程会预先铺好 /etc/kubernetes/manifests、kubelet.conf、pki/ca.crt，
// 而 10250 上通常已经有旧 kubelet 在监听——这四条正是"我们主动造成的、预期内的"报错，
// 少忽略一条 join 就会在这里失败；多忽略一条则会掩盖真正的环境问题。
var ignorePreflightWant = []string{
	"DirAvailable--etc-kubernetes-manifests",
	"FileAvailable--etc-kubernetes-kubelet.conf",
	"FileAvailable--etc-kubernetes-pki-ca.crt",
	"Port-10250",
}

// TestIgnorePreflightErrorsAreLocked 锁住脚本里的 --ignore-preflight-errors 取值：
// 它一变（无论是有意调整还是被误改）就必须有人重新审视上面那段理由。
func TestIgnorePreflightErrorsAreLocked(t *testing.T) {
	m := regexp.MustCompile(`(?m)^IGNORE_PREFLIGHT="\$\{IGNORE_PREFLIGHT:-([^}]*)\}"`).FindStringSubmatch(nodeJoinScript)
	if m == nil {
		t.Fatal("内嵌脚本里找不到 IGNORE_PREFLIGHT 的默认值定义")
	}
	got := strings.Split(m[1], ",")
	if len(got) != len(ignorePreflightWant) {
		t.Fatalf("ignore 名单长度变了：脚本 %v，期望 %v", got, ignorePreflightWant)
	}
	for i := range got {
		if strings.TrimSpace(got[i]) != ignorePreflightWant[i] {
			t.Fatalf("ignore 名单变了：脚本 %v，期望 %v", got, ignorePreflightWant)
		}
	}
}

// TestIgnorePreflightErrorsArePathDerived 说明这份名单的性质：
// 名字里出现路径片段，正是"随路径变化"的原因，不能用版本号推断。
func TestIgnorePreflightErrorsArePathDerived(t *testing.T) {
	for _, name := range ignorePreflightWant {
		switch {
		case strings.HasPrefix(name, "DirAvailable--"), strings.HasPrefix(name, "FileAvailable--"):
			if !strings.Contains(name, "etc-kubernetes") {
				t.Errorf("路径类错误名应含实际路径: %s", name)
			}
		case strings.HasPrefix(name, "Port-"):
			if !strings.HasSuffix(name, "10250") {
				t.Errorf("端口类错误名应指向 kubelet 端口: %s", name)
			}
		default:
			t.Errorf("未归类的 preflight 错误名: %s", name)
		}
	}
}
