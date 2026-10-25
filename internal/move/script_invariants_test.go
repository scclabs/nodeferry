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

// TestNodeScriptKeepsNoArchives 锁住一条边界，而不是一个实现细节：
//
// **节点上不留任何东西。** 从 A 搬到 B、从 B 搬回 A 是同一种操作，撤销靠"反向再 move 一次"，
// 不靠节点本地的快照/归档。因此内嵌脚本里不允许再出现归档机制——没有 BACKUP_ROOT、
// 没有 snapshot/rollback 子命令、detach 是**删除**而不是把身份文件搬进备份目录。
//
// 这条边界是有意与 `legacy/mc01-node-join.sh` 分叉的（legacy 冻结不改）：那边的 detach 会
// 先打快照再归档，本工具的前提（两个控制面都健康，目标侧有问题就拒绝执行）让这份归档
// 既没有用武之地，又会让旧集群的 CA 与客户端证书在节点上越积越多。
func TestNodeScriptKeepsNoArchives(t *testing.T) {
	for _, bad := range []string{"BACKUP_ROOT", "cmd_snapshot", "cmd_rollback", "restore.sh", "rollback-"} {
		if strings.Contains(nodeJoinScript, bad) {
			t.Errorf("内嵌脚本里不应再出现 %q：节点上不留归档/快照", bad)
		}
	}
	// detach 必须是删除：出现 mv 到备份目录就说明归档又回来了。
	detach := nodeJoinScript[strings.Index(nodeJoinScript, "cmd_detach() {"):]
	detach = detach[:strings.Index(detach, "\n}")]
	if !strings.Contains(detach, "rm -f") {
		t.Error("detach 应当直接删除旧身份文件")
	}
	if strings.Contains(detach, "mv -f") {
		t.Error("detach 不应再把身份文件搬到别处（那等于在节点上留归档）")
	}
}
