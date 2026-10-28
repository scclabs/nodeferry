package move

import (
	"path"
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
// 归档机制会让旧集群的 CA 与客户端证书在节点上越积越多，而撤销本来就靠反向再 move 一次
// （前提是两个控制面都健康，目标侧有问题就拒绝执行）。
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

// TestNodeScriptCommandsUsedByToolExist 锁定工具真正调用的脚本子命令都还在。
//
// 为什么用测试锁：cutover 一步内部按"停 kubelet → 删源集群记录 → 销毁旧身份 → 代理指向目标"
// 的顺序组合了脚本的 hygiene / purge 两个子命令——顺序本身就是那条不变量（删源集群记录必须
// 发生在 kubelet 已停之后、销毁身份之前）。脚本里少一个子命令，工具要到运行时才发现。
func TestNodeScriptCommandsUsedByToolExist(t *testing.T) {
	for _, cmd := range []string{"detach", "hygiene", "purge", "join", "verify"} {
		if !regexp.MustCompile(`(?m)^\s+` + cmd + `\)\s`).MatchString(nodeJoinScript) {
			t.Fatalf("脚本里找不到子命令 %s（工具运行时会用到它）", cmd)
		}
	}
}

// TestNodeScriptCmdAlwaysCarriesScriptPath 是回归用例：命令行必须是
// "<env 赋值...> <脚本路径> <子命令>"——脚本路径在 env 之后、子命令之前。
//
// 为什么值得单测：曾经的写法由调用方把整条命令行拼好传进来，`hygiene` 那一处漏了路径，
// 于是命令变成"去 PATH 里找一个叫 hygiene 的程序"。单元测试碰不到真机，这类错误只会在
// cutover 的第一步炸掉；把拼接收进一个纯函数后，这里就能钉住它。
func TestNodeScriptCmdAlwaysCarriesScriptPath(t *testing.T) {
	const script = "/opt/nodeferry/" + NodeJoinScriptName
	cases := []struct {
		name string
		env  []string
		sub  string
		want string
	}{
		{"无环境变量", nil, "hygiene", script + " hygiene"},
		{"带环境变量", []string{"FORCE=1", "MASTER=10.0.0.1"}, "purge", "FORCE=1 MASTER=10.0.0.1 " + script + " purge"},
		{"清理旧身份", []string{"MASTER=10.0.0.1"}, "detach", "MASTER=10.0.0.1 " + script + " detach"},
	}
	for _, c := range cases {
		if got := nodeScriptCmd(script, c.sub, c.env...); got != c.want {
			t.Fatalf("%s：命令行 = %q，期望 %q", c.name, got, c.want)
		}
	}
	// 带空格的路径必须被引号包住，否则会被远端 shell 拆成两个词。
	got := nodeScriptCmd("/tmp/my tools/x.sh", "detach")
	if !strings.Contains(got, "'/tmp/my tools/x.sh'") {
		t.Fatalf("含空格的脚本路径没有被引号包住：%q", got)
	}
	if !strings.HasSuffix(got, " detach") {
		t.Fatalf("子命令必须留在最后：%q", got)
	}
}

// TestNodeJoinScriptNameStaysInCleanupFamily 锁住"改名也要留在清理家族里"这条约束：
// EnsureNodeScript 用 nodeJoinScriptPattern 清掉节点上的历史副本，名字一旦跳出这个家族，
// 旧文件就永远留在节点上了（节点上不散落脚本是设计承诺之一）。
func TestNodeJoinScriptNameStaysInCleanupFamily(t *testing.T) {
	ok, err := path.Match(nodeJoinScriptPattern, NodeJoinScriptName)
	if err != nil {
		t.Fatalf("通配符非法 %q: %v", nodeJoinScriptPattern, err)
	}
	if !ok {
		t.Fatalf("下发名 %q 不匹配清理通配符 %q：改名后旧副本不会被清理", NodeJoinScriptName, nodeJoinScriptPattern)
	}
}

// TestNodeJoinScriptOutputsNoANSIColor 锁住"脚本输出是纯文本"这条约定。
//
// 为什么值得锁：脚本的 stdout 会被工具逐行搬进日志（`<子命令>: <行>`），
// ANSI 颜色控制码在那里不是颜色，而是一串读不懂的乱码——用户报的"颜色显示乱码"
// 就是它。判定结果靠行首标记 [ OK ] / [WARN] / [FAIL] 表达，不需要颜色。
// 又因为脚本按 sha256 下发到节点，这里一变就会被重新铺开，值得用测试拦住。
func TestNodeJoinScriptOutputsNoANSIColor(t *testing.T) {
	if i := strings.IndexByte(nodeJoinScript, 0x1b); i >= 0 {
		t.Fatalf("脚本第 %d 字节处出现真实 ESC 字节：颜色控制码进日志即乱码", i)
	}
	// 转义写法：$'\033[31m'、printf '\e[32m'、printf '\x1b[1m' 都要拦住。
	for _, bad := range []string{`\033`, `\e[`, `\x1b`} {
		if i := strings.Index(nodeJoinScript, bad); i >= 0 {
			t.Errorf("脚本第 %d 字节处出现转义写法 %q：脚本输出必须是纯文本", i, bad)
		}
	}
	// 换个马甲也不行：tput 是重新引入颜色的另一条常见路径。
	if regexp.MustCompile(`(^|[^A-Za-z])tput([^A-Za-z]|$)`).MatchString(nodeJoinScript) {
		t.Error("脚本里不应调用 tput：它会把颜色控制码重新带回日志")
	}
}
