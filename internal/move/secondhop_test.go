package move

import (
	"regexp"
	"strings"
	"testing"
)

// TestSecondHopProbeMirrorsScriptSSHOpts 钉住“Go 侧探测的 ssh 选项 == 脚本的 SSH_OPTS”。
//
// 为什么值得锁：这一跳的失败原因几乎都藏在选项里——少了 StrictHostKeyChecking=accept-new
// 就测不出真实的 known_hosts 行为，少了 UserKnownHostsFile 就会去看别的 known_hosts 而
// “看起来是好的”。两侧一旦漂移，这个预检给出的就是假的安心。
func TestSecondHopProbeMirrorsScriptSSHOpts(t *testing.T) {
	m := regexp.MustCompile(`(?s)SSH_OPTS=\((.*?)\)`).FindStringSubmatch(nodeJoinScript)
	if m == nil {
		t.Fatal("脚本里找不到 SSH_OPTS 定义")
	}
	optsOf := func(s string) map[string]bool {
		set := map[string]bool{}
		for _, f := range strings.Fields(s) {
			if f != "-o" {
				set[f] = true
			}
		}
		return set
	}
	script, goSide := optsOf(m[1]), optsOf(secondHopSSHOpts)
	for k := range script {
		if !goSide[k] {
			t.Errorf("脚本 SSH_OPTS 有 %q，Go 侧探测漏了：预检会与真实行为不一致", k)
		}
	}
	for k := range goSide {
		if !script[k] {
			t.Errorf("Go 侧探测多了 %q，脚本 SSH_OPTS 里没有：两边必须一致", k)
		}
	}
}

// TestSecondHopHint 把最常见的几种失败翻成可以照抄的动作——首要是真机上遇到的那个：
// known_hosts 里留着目标控制面的旧 host key（输出最长、最容易被一眼跳过的那一种）。
func TestSecondHopHint(t *testing.T) {
	cases := []struct{ name, stderr, want string }{
		{"host key 变更", "WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!\nHost key verification failed.", "known_hosts -R"},
		{"免密没建", "Permission denied (publickey).", "authorized_keys"},
		{"端口不通", "ssh: connect to host 192.0.2.21 port 22: Connection refused", "22 端口"},
		{"其它", "something else", "ssh -v"},
	}
	for _, c := range cases {
		if got := secondHopHint("192.0.2.21", c.stderr); !strings.Contains(got, c.want) {
			t.Errorf("%s：hint = %q，期望包含 %q", c.name, got, c.want)
		}
	}
}

// TestScriptFailSummary 用真机日志的样本：错误摘要必须自己说清哪一项没通过。
//
// 为什么需要：RunScript 的错误描述只是“<内嵌脚本 N 字节>”，而脚本把 [FAIL] 写在 stdout、
// stderr 为空——真机上那次失败的错误摘要因此对排障零信息，操作者只能翻回上面的日志逐行找。
func TestScriptFailSummary(t *testing.T) {
	out := strings.Join([]string{
		"  [ OK ] kubelet active",
		"  [ OK ] 10250 已监听",
		"  [FAIL]   与 MASTER=192.168.3.21 的集群 CA 不一致（?）",
		"  [WARN] 近期错误（已过滤正常噪声）:",
		"  PASS=9  WARN=1  FAIL=1",
		"",
	}, "\n")
	got := scriptFailSummary(out)
	for _, want := range []string{"[FAIL]   与 MASTER=192.168.3.21", "PASS=9  WARN=1  FAIL=1"} {
		if !strings.Contains(got, want) {
			t.Errorf("摘要应包含 %q，实际：%q", want, got)
		}
	}
	if strings.Contains(got, "[ OK ]") {
		t.Errorf("摘要里不该带 [ OK ] 行：%q", got)
	}
	if got := scriptFailSummary("  [ OK ] 一切正常\n"); got != "" {
		t.Errorf("没有失败项时应返回空串，实际：%q", got)
	}
	if got := scriptFailSummary(""); got != "" {
		t.Errorf("空输出应返回空串，实际：%q", got)
	}
}

// TestScriptFailSummaryCapsLines 失败项很多时只列前几条并报数，避免错误信息被刷屏。
func TestScriptFailSummaryCapsLines(t *testing.T) {
	var b strings.Builder
	for i := 0; i < scriptFailSummaryMax+3; i++ {
		b.WriteString("  [FAIL] 第 N 项失败\n")
	}
	got := scriptFailSummary(b.String())
	if n := strings.Count(got, "[FAIL]"); n != scriptFailSummaryMax {
		t.Errorf("最多列 %d 条失败，实际列了 %d 条：%q", scriptFailSummaryMax, n, got)
	}
	if !strings.Contains(got, "还有 3 项失败") {
		t.Errorf("截断后要说明还有多少条，实际：%q", got)
	}
}

// TestResultMigrationDone 锁住“搬迁已完成、只是验收没过”的判定。
//
// 为什么值得锁：失败提示的主语与“掉头”建议都取决于它——把“验收没通过”说成“搬迁失败”，
// 再并列给出“掉头（撤销）”，等于用一次不可逆的动作去回应一个可能出在自检自身的问题。
func TestResultMigrationDone(t *testing.T) {
	cases := []struct {
		name string
		res  Result
		want bool
	}{
		{"验收失败（有源）：破坏性步骤都走完了", Result{Path: PathSource, FailedAt: "verify"}, true},
		{"验收失败（无源接入）：node-prep 与 join 都走完了", Result{Path: PathNoSource, FailedAt: "verify"}, true},
		{"验收失败（只做验收）：什么都没动过", Result{Path: PathVerifyOnly, FailedAt: "verify"}, false},
		{"cutover 失败：不可逆窗口还开着", Result{Path: PathSource, FailedAt: "cutover"}, false},
		{"join 失败：窗口没关上", Result{Path: PathSource, FailedAt: "join"}, false},
		{"预检失败", Result{Path: PathSource, FailedAt: "preflight"}, false},
		{"没有失败步骤", Result{Path: PathSource}, false},
		{"步骤名不在表里", Result{Path: PathSource, FailedAt: "whatever"}, false},
	}
	for _, c := range cases {
		if got := c.res.MigrationDone(); got != c.want {
			t.Errorf("%s：MigrationDone() = %v，期望 %v", c.name, got, c.want)
		}
	}
	var nilRes *Result
	if nilRes.MigrationDone() {
		t.Error("nil Result 既不能 panic，也不能报告“搬迁已完成”")
	}
}

// TestLastLine 取最后一句并剥掉 CR：ssh 的 known_hosts 告警是一整段带 CR 的横幅，
// 只有最后一句说明问题；原样塞进日志就是刷屏 + 乱码（这正是用户在日志里看到的乱码来源之一）。
func TestLastLine(t *testing.T) {
	banner := "@@@@@@@@@@@@@@@@@@@@@@@\r\n" +
		"@  WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!  @\r\n" +
		"IT IS POSSIBLE THAT SOMEONE IS DOING SOMETHING NASTY!\r\n" +
		"Host key verification failed.\r\n"
	if got := lastLine(banner); got != "Host key verification failed." {
		t.Errorf("lastLine = %q，期望最后一句且不带 CR", got)
	}
	if got := lastLine(""); got != "" {
		t.Errorf("空输入应返回空串，实际 %q", got)
	}
	if got := lastLine("\x1b[31m红色\x1b[0m\n"); got != "红色" {
		t.Errorf("应剥掉 ANSI 控制码，实际 %q", got)
	}
}
