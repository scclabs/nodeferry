package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/systemd"
)

// 这一组测试盯的是 `service`：现状不好也算"成功回答"（status）、改成没成必须算失败（restart）、
// 远程命令只由白名单子命令拼成。

// svcRunner 假装节点上的 systemd 与 journalctl。
type svcRunner struct {
	mu sync.Mutex
	// statusOut/statusErr 是 `systemctl status` 的回答（inactive 时 exit 3、单元不存在时 exit 4）。
	statusOut string
	statusErr error
	// active 是当前状态；becomeActive 决定 restart 之后它会不会起来。
	active       bool
	becomeActive bool
	journal      string
	// tail 是 `tail` 读运行日志文件的回答；tailMissing 模拟文件不存在（tail 退 1）。
	tail        string
	tailMissing bool
	restartErr  error
	calls       [][]string
}

func (r *svcRunner) Run(_ context.Context, argv []string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string(nil), argv...))
	if len(argv) == 0 {
		return "", errors.New("空命令")
	}
	switch {
	case argv[0] == "systemctl" && len(argv) > 1 && argv[1] == "status":
		return r.statusOut, r.statusErr
	case argv[0] == "systemctl" && len(argv) > 1 && argv[1] == "restart":
		if r.restartErr != nil {
			return "", r.restartErr
		}
		r.active = r.becomeActive
		return "", nil
	case argv[0] == "systemctl" && len(argv) > 1 && argv[1] == "is-active":
		if r.active {
			return "active", nil
		}
		return "inactive", exitStatus(3)
	case argv[0] == "systemctl" && len(argv) > 1 && argv[1] == "is-enabled":
		return "enabled", nil
	case argv[0] == "journalctl":
		return r.journal, nil
	case argv[0] == "tail":
		if r.tailMissing {
			return "", exitStatus(1)
		}
		return r.tail, nil
	}
	return "", nil
}

func (r *svcRunner) has(prefix ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if len(c) < len(prefix) {
			continue
		}
		ok := true
		for i, p := range prefix {
			if c[i] != p {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// exitStatus 造一个真的 `*exec.ExitError`：exitCode 依赖它，用假错误测不出真实分支。
//
// 故意真跑一次 `sh -c exit N`：这样测到的是"从进程退出码里读出类别"这条真路径，
// 而不是我们自己造的一个形状碰巧相同的错误。
func exitStatus(code int) error {
	return exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
}

func TestServiceStatusLocalInactiveIsStillAnAnswer(t *testing.T) {
	run := &svcRunner{statusOut: "nodeferry-agent.service - Nodeferry agent\n   Active: inactive (dead)", statusErr: exitStatus(3)}
	out, err := AgentServiceLocal(context.Background(), ServiceOptions{Action: ServiceStatus, Unit: systemd.AgentUnit, Runner: run})
	if err != nil {
		t.Fatalf("单元没在跑不是命令失败（现状不好也是成功回答）: %v", err)
	}
	if !strings.Contains(out, "inactive") || !strings.Contains(out, "Active: inactive") {
		t.Errorf("要把状态原文与结论都给出来：%s", out)
	}
}

func TestServiceStatusLocalAbsentUnit(t *testing.T) {
	run := &svcRunner{statusErr: exitStatus(4)}
	_, err := AgentServiceLocal(context.Background(), ServiceOptions{Action: ServiceStatus, Unit: systemd.AgentUnit, Runner: run})
	if err == nil {
		t.Fatal("单元不存在要报出来（这台机器还没装）")
	}
	if !strings.Contains(err.Error(), "agent install") {
		t.Errorf("错误里要写清下一步怎么装：%v", err)
	}
}

func TestServiceStatusLocalReportsUnavailableSystemd(t *testing.T) {
	run := &svcRunner{statusErr: errors.New("exec: \"systemctl\": executable file not found in $PATH")}
	if _, err := AgentServiceLocal(context.Background(), ServiceOptions{Action: ServiceStatus, Unit: systemd.AgentUnit, Runner: run}); err == nil {
		t.Fatal("systemctl 都跑不了时必须失败（不能默默当成 inactive）")
	}
}

func TestServiceRestartLocalWaitsForActive(t *testing.T) {
	run := &svcRunner{becomeActive: true}
	out, err := AgentServiceLocal(context.Background(), ServiceOptions{Action: ServiceRestart, Unit: systemd.AgentUnit, Runner: run, Wait: 500 * time.Millisecond})
	if err != nil {
		t.Fatalf("重启失败: %v", err)
	}
	if !run.has("systemctl", "restart", systemd.AgentUnit) {
		t.Error("要真的调 systemctl restart")
	}
	if !strings.Contains(out, "active") {
		t.Errorf("结论要说清它现在在跑：%s", out)
	}
}

func TestServiceRestartLocalReportsNotActiveWithJournal(t *testing.T) {
	run := &svcRunner{becomeActive: false, journal: "agent[1]: token 非法"}
	_, err := AgentServiceLocal(context.Background(), ServiceOptions{Action: ServiceRestart, Unit: systemd.AgentUnit, Runner: run, Wait: 200 * time.Millisecond})
	if err == nil {
		t.Fatal("重启后没起来必须失败（systemctl 返回 0 不代表服务好了）")
	}
	if !strings.Contains(err.Error(), "active") {
		t.Errorf("错误要说清“没变成 active”：%v", err)
	}
}

func TestServiceLogsLocalReturnsJournalText(t *testing.T) {
	run := &svcRunner{journal: "line1\nline2"}
	out, err := AgentServiceLocal(context.Background(), ServiceOptions{Action: ServiceLogs, Unit: systemd.AgentUnit, Runner: run, Lines: 20})
	if err != nil {
		t.Fatalf("取日志失败: %v", err)
	}
	if !strings.Contains(out, "line2") {
		t.Errorf("日志原文就是交付物：%s", out)
	}
	if !run.has("journalctl", "-u", systemd.AgentUnit, "-n", "20") {
		t.Error("要按 --lines 取行数")
	}
}

// 运行日志文件存在时，service logs 读它（运维主出口），并标明来源。
func TestServiceLogsPrefersRunLogFile(t *testing.T) {
	run := &svcRunner{tail: "hub line A\nhub line B", journal: "systemd noise"}
	out, err := AgentServiceLocal(context.Background(), ServiceOptions{
		Action: ServiceLogs, Unit: systemd.HubUnit, Runner: run, Lines: 20, LogFile: "/root/.nodeferry/logs/hub-2026-11-20.log",
	})
	if err != nil {
		t.Fatalf("取日志失败: %v", err)
	}
	if !strings.Contains(out, "hub line B") || strings.Contains(out, "systemd noise") {
		t.Errorf("应读运行日志文件而不是 journal：%s", out)
	}
	if !strings.Contains(out, "# source: /root/.nodeferry/logs/hub-2026-11-20.log") {
		t.Errorf("要标明来源：%s", out)
	}
	if !run.has("tail", "-n", "20", "/root/.nodeferry/logs/hub-2026-11-20.log") {
		t.Error("要按 --lines 取尾部")
	}
}

// 文件还不存在（服务从未成功启动）时退回 journal，并说明它是回退来源。
func TestServiceLogsFallsBackToJournalWhenFileMissing(t *testing.T) {
	run := &svcRunner{tailMissing: true, journal: "Failed to start: bad config"}
	out, err := AgentServiceLocal(context.Background(), ServiceOptions{
		Action: ServiceLogs, Unit: systemd.HubUnit, Runner: run, Lines: 20, LogFile: "/root/.nodeferry/logs/hub-x.log",
	})
	if err != nil {
		t.Fatalf("回退 journal 不应报错: %v", err)
	}
	if !strings.Contains(out, "bad config") {
		t.Errorf("回退时要带上 journal 原文：%s", out)
	}
	if !strings.Contains(out, "run log file does not exist yet") {
		t.Errorf("回退要说明来源：%s", out)
	}
}

func TestServiceRejectsUnknownAction(t *testing.T) {
	if _, err := AgentServiceLocal(context.Background(), ServiceOptions{Action: "reload", Runner: &svcRunner{}}); err == nil {
		t.Fatal("不认识的动作要拒绝")
	}
}

// fakeServiceNode 记账执行机下发的远程命令。
type fakeServiceNode struct {
	out      string
	err      error
	mu       sync.Mutex
	commands [][]string
}

func (n *fakeServiceNode) Run(_ context.Context, argv []string) (string, error) {
	n.mu.Lock()
	n.commands = append(n.commands, append([]string(nil), argv...))
	n.mu.Unlock()
	return n.out, n.err
}

func (n *fakeServiceNode) RunStdin(_ context.Context, argv []string, _ []byte) (string, error) {
	return n.Run(context.Background(), argv)
}

func (n *fakeServiceNode) Push(context.Context, string, string) error { return nil }

func TestAgentServiceBuildsWhitelistedRemoteArgv(t *testing.T) {
	node := &fakeServiceNode{out: "单元 x：active / enabled"}
	res, err := AgentService(context.Background(), ServiceRunOptions{
		Targets:    []string{"cn-1"},
		Action:     ServiceLogs,
		Lines:      20,
		NodeBinary: "/root/.nodeferry/bin/nodeferry",
		OpenNode:   func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	want := []string{"/root/.nodeferry/bin/nodeferry", "agent", "service", "--local", "--action", "logs", "--lines", "20"}
	got := node.commands[0]
	if len(got) != len(want) {
		t.Fatalf("远程 argv 不对：%v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("远程 argv 第 %d 项应当是 %q：%v", i, want[i], got)
		}
	}
	if res.Nodes[0].Output == "" || res.Failed() {
		t.Errorf("节点输出要带回来：%+v", res.Nodes[0])
	}
}

func TestAgentServiceMarksUnreachable(t *testing.T) {
	dead := exitcode.Wrap(exitcode.NodeUnreachable, errors.New("ssh: connect to host cn-2: No route to host"))
	res, err := AgentService(context.Background(), ServiceRunOptions{
		Targets:  []string{"cn-2"},
		Action:   ServiceStatus,
		OpenNode: func(string) NodeSession { return &fakeServiceNode{err: dead} },
	})
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if !res.Unreachable() || !res.Failed() {
		t.Errorf("连不上要单独记：%+v", res.Nodes[0])
	}
}
