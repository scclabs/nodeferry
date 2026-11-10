package move

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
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

// shellFunc 取出脚本里某个函数的函数体（含定义行），供“按函数”断言使用。
func shellFunc(t *testing.T, name string) string {
	t.Helper()
	start := strings.Index(nodeJoinScript, name+"() {")
	if start < 0 {
		t.Fatalf("内嵌脚本里找不到函数 %s", name)
	}
	body := nodeJoinScript[start:]
	if end := strings.Index(body, "\n}"); end >= 0 {
		body = body[:end]
	}
	return body
}

// TestVerifyCrossCheckSeparatesUnreachableFromMismatch 锁住 verify 交叉校验的三态语义。
//
// 为什么值得锁：真机上出现过“搬迁其实成功、却被判失败”——节点已在目标集群、join 门禁也过了，
// 但节点 → 目标控制面的第二跳 SSH 没打通（known_hosts 冲突 / 免密没建 / 22 被拦），于是取不到
// 控制面 CA，而脚本把“取不到”和“不一致”合并成同一个 FAIL（日志里写作“不一致（?）”），
// verify 步骤以退出码 1 结束，失败提示里还并列着“掉头（撤销）”——假红灯会诱导操作者把一台
// 已经正确就位的节点再搬回去。取不到控制面 CA ≠ CA 不一致：这条交叉校验是冗余的
// （硬判据 kubelet.conf == 节点 ca.crt 不依赖它），只能以 WARN 跳过。
func TestVerifyCrossCheckSeparatesUnreachableFromMismatch(t *testing.T) {
	body := shellFunc(t, "crosscheck_master_ca")
	if !strings.Contains(body, "取不到 MASTER=") {
		t.Error("取不到控制面 CA 时必须单独说明取不到，不能与“不一致”合并")
	}
	if !strings.Contains(body, `elif [[ "$want" == "$mfp" ]]`) {
		t.Error("只有在真的取到控制面 CA 时才允许比对（两侧都要有值）")
	}
	if !strings.Contains(body, `bad "  与 MASTER=`) {
		t.Error("真不一致仍然必须报 FAIL")
	}
	if strings.Contains(nodeJoinScript, "${mfp:-?}") {
		t.Error("不要再出现“不一致（?）”这种写法：问号代表取不到值，与不一致不是一回事")
	}
	// 取不到时要把它为什么取不到带出来，否则真机上只能靠猜（stderr 原先被 2>/dev/null 吞掉）。
	if !strings.Contains(nodeJoinScript, "MASTER_FP_ERR") {
		t.Error("取不到控制面 CA 时应保留 SSH/openssl 的首行原因，便于排障")
	}
	if !strings.Contains(shellFunc(t, "cmd_verify"), `crosscheck_master_ca "$cfp"`) {
		t.Error("cmd_verify 的硬判据通过后应调用 crosscheck_master_ca，而不是自己再判一次")
	}
}

// TestVerifyCrossCheckThreeStates 用真 bash 跑一遍三态：取不到 → WARN、取到且相同 → OK、
// 取到但不同 → FAIL。三个计数器是 verify 退出码的来源，所以这里钉的是“退出码不受第二跳影响”。
func TestVerifyCrossCheckThreeStates(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("环境里没有 bash：跳过行为用例（文本不变量由 TestVerifyCrossCheckSeparatesUnreachableFromMismatch 守着）")
	}
	script, err := filepath.Abs(filepath.Join("scripts", NodeJoinScriptName))
	if err != nil {
		t.Fatalf("定位内嵌脚本失败: %v", err)
	}
	const localFP = "9b36ca802de5c1f0aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// source 脚本（屏蔽 exit），把 master_ca_fp 打桩成“控制面上的 CA 指纹”，然后看计数器。
	harness := `exit() { :; }
source "$1" >/dev/null 2>&1 || true
master_ca_fp() { MASTER_FP_OUT="$STUB_MFP"; MASTER_FP_ERR="${STUB_ERR:-}"; }
MASTER=192.168.3.21; MASTER_WAS_SET=1
crosscheck_master_ca "$LOCAL_FP"
printf 'RESULT PASS=%d WARN=%d FAIL=%d\n' "$PASS_N" "$WARN_N" "$FAIL_N"`
	cases := []struct {
		name                         string
		mfp, errText                 string
		wantPASS, wantWARN, wantFAIL int
		wantOut                      string
	}{
		{"取不到控制面 CA（第二跳不通）", "", "Host key verification failed.", 0, 1, 0, "取不到 MASTER=192.168.3.21"},
		{"与控制面 CA 一致", localFP, "", 1, 0, 0, "且与 MASTER=192.168.3.21 的集群 CA 一致"},
		{"与控制面 CA 不一致", "deadbeef1234c1f0aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "", 0, 0, 1, "不一致"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(bash, "-c", harness, "harness", script)
			// 在临时目录里 source：脚本顶层会 mkdir TOOLS_DIR/logs，别落在仓库里。
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(),
				"STUB_MFP="+c.mfp, "STUB_ERR="+c.errText, "LOCAL_FP="+localFP)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("harness 执行失败: %v\n%s", err, out)
			}
			got := string(out)
			want := fmt.Sprintf("RESULT PASS=%d WARN=%d FAIL=%d", c.wantPASS, c.wantWARN, c.wantFAIL)
			if !strings.Contains(got, want) {
				t.Errorf("三态结果不对：期望 %q\n实际输出:\n%s", want, got)
			}
			if !strings.Contains(got, c.wantOut) {
				t.Errorf("输出里应包含 %q\n实际输出:\n%s", c.wantOut, got)
			}
			if c.errText != "" && !strings.Contains(got, c.errText) {
				t.Errorf("取不到值时应把原因 %q 一起带出来，否则真机上只能猜", c.errText)
			}
		})
	}
}

// TestVerifyContainerCountUsesNewlineTerminatedPrintf 是回归用例：真机日志里出现过
// “本机容器: 7 个”下面却列了 8 行——命令替换会吃掉尾部换行，`printf '%s' | wc -l`
// 得到的是 行数-1。计数与列表必须对得上，否则读日志的人会以为漏了一行。
func TestVerifyContainerCountUsesNewlineTerminatedPrintf(t *testing.T) {
	body := shellFunc(t, "cmd_verify")
	if strings.Contains(body, `printf '%s' "$ps" | wc -l`) {
		t.Error("容器计数少算一行：printf 不带换行再 wc -l，数的是换行符而不是行数")
	}
	if !strings.Contains(body, `printf '%s\n' "$ps" | grep -c .`) {
		t.Error("容器计数应先用 printf 补一个换行，再 grep -c . 计数")
	}
}

// TestKubeletErrorWindowStartsAfterKubeletStart 锁住“join 后的必然噪声不算错误”。
//
// 真机日志里，verify 每次都会抓到头几十秒的 NetworkPluginNotReady 与投影卷 not registered——
// 那是 CNI 还没起、kubelet 刚写身份的必然过程，不是故障。固定回看 10 分钟会把它们全部算成
// “近期错误”；窗口应当从“kubelet 本次启动 + 宽限期”开始，且启动不足宽限期时明确跳过。
func TestKubeletErrorWindowStartsAfterKubeletStart(t *testing.T) {
	body := shellFunc(t, "cmd_verify")
	if strings.Contains(nodeJoinScript, `journalctl -u kubelet --since '-10 min'`) {
		t.Error("报错窗口不应再固定回看 10 分钟：join 后的必然噪声会被算成错误")
	}
	for _, want := range []string{"ActiveEnterTimestampMonotonic", `--since "$since"`, "grace"} {
		if !strings.Contains(body, want) {
			t.Errorf("报错窗口应按“kubelet 本次启动 + 宽限期”计算，缺少 %q", want)
		}
	}
	if !strings.Contains(body, "本轮跳过报错检查") {
		t.Error("启动尚不足宽限期时应明确说明跳过，而不是假装“无明显错误”")
	}
	// 跳过必须附带“怎么补上这一项”，否则运维会以为这项检查永远不做了。
	if !strings.Contains(body, "重跑一次就会补上") {
		t.Error("跳过报错检查时应告诉运维：过了宽限期重跑一次即可补上这一项")
	}
}

// TestVerifyCrossCheckReportsWhyItCouldNotReadMaster 用真 bash 端到端跑一次“第二跳不通”：
// 消息里必须带上 ssh 给出的原因。
//
// 这条用例是补真机上踩到的坑：crosscheck 曾经用 `mfp="$(master_ca_fp)"` 取值，而命令替换是
// 子 shell——master_ca_fp 在里面设的 MASTER_FP_ERR 传不出来，于是“为什么取不到”永远是空的，
// 只剩一句“SSH 未打通”，排障价值几乎为零。这里打桩 ssh_master 的 stderr，钉住原因能传到消息里。
func TestVerifyCrossCheckReportsWhyItCouldNotReadMaster(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("环境里没有 bash：跳过行为用例")
	}
	script, err := filepath.Abs(filepath.Join("scripts", NodeJoinScriptName))
	if err != nil {
		t.Fatalf("定位内嵌脚本失败: %v", err)
	}
	harness := `exit() { :; }
source "$1" >/dev/null 2>&1 || true
ssh_master() {
  printf '@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@\n' >&2
  printf '@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\n' >&2
  printf 'Host key verification failed.\r\n' >&2   # 真机上 ssh 这里带 CR，别让它进日志
  return 255
}
MASTER=192.168.3.21; MASTER_WAS_SET=1
crosscheck_master_ca "$LOCAL_FP"
printf 'RESULT PASS=%d WARN=%d FAIL=%d\n' "$PASS_N" "$WARN_N" "$FAIL_N"`
	cmd := exec.Command(bash, "-c", harness, "harness", script)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "LOCAL_FP=deadbeef")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("harness 执行失败: %v\n%s", err, out)
	}
	got := string(out)
	if !strings.Contains(got, "取不到 MASTER=192.168.3.21") {
		t.Errorf("取不到控制面 CA 时应 WARN 说明：\n%s", got)
	}
	if !strings.Contains(got, "Host key verification failed.") {
		t.Errorf("WARN 必须带上 ssh 给出的原因（命令替换会丢掉它）：\n%s", got)
	}
	if strings.Contains(got, "\r") {
		t.Errorf("原因里不能留 CR（ssh 的 host key 告警带 \\r，原样进日志就是乱码）：%q", got)
	}
	if !strings.Contains(got, "RESULT PASS=0 WARN=1 FAIL=0") {
		t.Errorf("取不到控制面 CA 只能 WARN，不能算失败：\n%s", got)
	}
}

// TestCrossCheckReadsMasterFPThroughGlobal 锁住调用方式：crosscheck 必须直接调用
// master_ca_fp 并读 MASTER_FP_OUT，不能写 `$(master_ca_fp)`——那会让失败原因永远为空。
func TestCrossCheckReadsMasterFPThroughGlobal(t *testing.T) {
	body := shellFunc(t, "crosscheck_master_ca")
	if strings.Contains(body, "$(master_ca_fp)") {
		t.Error("crosscheck_master_ca 不能用 $(master_ca_fp)：子 shell 里设的 MASTER_FP_ERR 会丢")
	}
	if !strings.Contains(body, `mfp="$MASTER_FP_OUT"`) {
		t.Error("crosscheck_master_ca 应从 MASTER_FP_OUT 取结果（配合直接调用 master_ca_fp）")
	}
}

// TestJoinUsesThreeStateCACheck 锁住 cmd_join 里两处 CA 核对的形态。
//
// 为什么值得锁：真机上撞到的是"节点无法 SSH 到目标控制面"，而旧写法在取不到控制面 CA 时
// 会照样打印 ok「已存在的 ca.crt 与集群一致」「CA hash 与控制面一致」——把"根本没核对"
// 报成"核对通过"。这与本仓库"取不到值不算通过"的原则相反，也和 verify 那边已经修好的
// 三态语义不一致（同一件事的两种说法会让人以为 join 真的核对过了）。
func TestJoinUsesThreeStateCACheck(t *testing.T) {
	join := shellFunc(t, "cmd_join")
	if n := strings.Count(join, "master_ca_agreement"); n != 2 {
		t.Errorf("cmd_join 里两处 CA 核对（已存在的 ca.crt、JOIN_TOKEN_CACERT_HASH）都要走三态 helper，实际 %d 处", n)
	}
	if strings.Contains(join, "$(master_ca_fp)") || strings.Contains(join, "mfp2") {
		t.Error("cmd_join 不能再自己取控制面 CA 指纹：$(...) 是子 shell，取不到时的原因会丢，而且会被报成一致")
	}
	if strings.Contains(nodeJoinScript, `ok "已存在的 ca.crt 与集群一致"`) {
		t.Error("不许再出现「已存在的 ca.crt 与集群一致」这种无条件 ok：取不到控制面 CA 时它并不成立")
	}
}

// TestMasterCAAgreementThreeStates 用真 bash 跑一遍 master_ca_agreement 的三态。
//
// 三个计数器是 join 退出码的来源：第二跳不通只能 WARN（这条核对本来就是冗余的——硬判据是
// kubeadm 的 CA hash 与 apiserver 实测），但绝不能算 PASS；真不一致必须 FAIL 并给出处置建议。
func TestMasterCAAgreementThreeStates(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("环境里没有 bash：跳过行为用例（文本不变量由 TestJoinUsesThreeStateCACheck 守着）")
	}
	script, err := filepath.Abs(filepath.Join("scripts", NodeJoinScriptName))
	if err != nil {
		t.Fatalf("定位内嵌脚本失败: %v", err)
	}
	const localFP = "9b36ca802de5c1f0aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	harness := `exit() { :; }
source "$1" >/dev/null 2>&1 || true
master_ca_fp() { MASTER_FP_OUT="$STUB_MFP"; MASTER_FP_ERR="${STUB_ERR:-}"; }
MASTER=192.168.3.21
master_ca_agreement "$LOCAL_FP" "已存在的 ca.crt" "先 purge"
printf 'RESULT PASS=%d WARN=%d FAIL=%d\n' "$PASS_N" "$WARN_N" "$FAIL_N"`
	cases := []struct {
		name                         string
		mfp, errText                 string
		wantPASS, wantWARN, wantFAIL int
		wantOut, wantAlso            string
		wantDie                      bool   // 不一致时必须走 die（join 要停），而不是只记一个 bad
		why                          string // 这一行的语义，失败时好读
	}{
		// die 与 bad 的区别：die 打 [ERROR] 并 exit 1（harness 里 exit 被打桩，所以 FAIL_N 不增），
		// 这正是 join 想要的——不一致就不能继续往目标集群 join。
		{"取不到控制面 CA（第二跳不通）", "", "Permission denied (publickey).", 0, 1, 0,
			"未核对已存在的 ca.crt", "Permission denied (publickey).", false,
			"取不到 ≠ 一致：只能是 WARN，不能算 PASS"},
		{"与集群 CA 一致", localFP, "", 1, 0, 0,
			"已存在的 ca.crt与 MASTER=192.168.3.21 的集群 CA 一致", "", false,
			"真核对上了才允许报一致"},
		{"与集群 CA 不一致", "deadbeef1234c1f0aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "", 0, 0, 0,
			"先 purge", "不一致", true,
			"不一致必须 [ERROR] 中止，并给出处置建议"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(bash, "-c", harness, "harness", script)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(),
				"STUB_MFP="+c.mfp, "STUB_ERR="+c.errText, "LOCAL_FP="+localFP)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("harness 执行失败: %v\n%s", err, out)
			}
			got := string(out)
			want := fmt.Sprintf("RESULT PASS=%d WARN=%d FAIL=%d", c.wantPASS, c.wantWARN, c.wantFAIL)
			if !strings.Contains(got, want) {
				t.Errorf("三态结果不对：期望 %q\n实际输出:\n%s", want, got)
			}
			if !strings.Contains(got, c.wantOut) {
				t.Errorf("输出里应包含 %q\n实际输出:\n%s", c.wantOut, got)
			}
			if c.wantAlso != "" && !strings.Contains(got, c.wantAlso) {
				t.Errorf("输出里应包含 %q\n实际输出:\n%s", c.wantAlso, got)
			}
			if die := strings.Contains(got, "[ERROR]"); die != c.wantDie {
				t.Errorf("%s：期望 wantDie=%v，实际 %v\n%s", c.why, c.wantDie, die, got)
			}
		})
	}
}
