package hub

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/notify"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/wire"
)

// wecomFixture 起一台配了企业微信通道的 hub，返回收到的消息体。
func wecomFixture(t *testing.T) (*fixture, func() []string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // 待发目录落在 ~/.nodeferry/notify
	var mu sync.Mutex
	var got []string
	bot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, string(body))
		mu.Unlock()
		_, _ = io.WriteString(w, `{"errcode":0}`)
	}))
	t.Cleanup(bot.Close)
	urlFile := filepath.Join(t.TempDir(), "url")
	if err := os.WriteFile(urlFile, []byte(bot.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFixtureWith(t, func(c *rolecfg.Hub) {
		c.Notify = rolecfg.Notify{Channels: []rolecfg.NotifyChannel{{Type: "wecom", URLFile: urlFile}}}
	})
	return f, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

func TestFinishedMoveSendsNotification(t *testing.T) {
	f, messages := wecomFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.connectAgent(t, ctx, newRecordingAgent())
	stubTokenWriter(f)
	stubRuntimeFetch(f)
	stubSourceCluster(f)
	stubGatePasses(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b", Nodes: []string{testName},
		Actions: []wire.Action{wire.Action_FACTS, wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY},
	})
	waitFor(t, func() bool { return len(messages()) == 1 }, "one notification")
	msg := messages()[0]
	for _, want := range []string{"cluster-a → cluster-b", snap.GetBatchId(), "已切换 1", testName, "人工触发"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message misses %q: %s", want, msg)
		}
	}
}

func TestBatchNotificationResults(t *testing.T) {
	f := newFixture(t)
	node := func(name string) batchNode { return batchNode{MachineID: name, Name: name} }
	b, err := f.srv.batches.create(BatchSpec{
		ID: "b1", FromCluster: "cluster-a", ToCluster: "cluster-b", Concurrency: 1,
		Trigger: notify.TriggerScheduler,
		Actions: []contract.Action{contract.ActionCutover, contract.ActionJoin, contract.ActionVerify},
		Nodes:   []batchNode{node("moved"), node("already"), node("broken"), node("busy"), node("lost")},
		Skipped: []notify.Node{{Name: "cooling", Result: notify.Skipped, Reason: "cooldown"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	record := func(n string, a contract.Action, st contract.State) {
		b.recordAction(f.srv.batches, TaskResult{BatchID: "b1", MachineID: n, Name: n, Action: a, State: st, Reason: "boom", Value: contract.ZeroResult(a)})
	}
	record("moved", contract.ActionJoin, contract.StateSucceeded)
	record("moved", contract.ActionVerify, contract.StateSucceeded)
	record("already", contract.ActionVerify, contract.StateSucceeded)
	record("broken", contract.ActionJoin, contract.StateSucceeded)
	record("broken", contract.ActionVerify, contract.StateFailed)
	for n, st := range map[string]string{"moved": "done", "already": "done", "broken": "failed", "busy": "skipped", "lost": "unknown"} {
		b.setNodeState(f.srv.batches, node(n), st, "why-"+n)
	}

	at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	ev, ok := batchNotification(b, at)
	if !ok {
		t.Fatal("a move batch must produce an event")
	}
	if !ev.Time.Equal(at) {
		t.Errorf("ev.Time = %v, want %v", ev.Time, at)
	}
	got := map[string]notify.Result{}
	for _, n := range ev.Nodes {
		got[n.Name] = n.Result
	}
	want := map[string]notify.Result{"moved": notify.Switched, "already": notify.Unchanged,
		"broken": notify.Failed, "busy": notify.Skipped, "lost": notify.Unknown, "cooling": notify.Skipped}
	for n, r := range want {
		if got[n] != r {
			t.Errorf("%s = %q, want %q", n, got[n], r)
		}
	}
	if ev.Trigger != notify.TriggerScheduler || ev.From != "cluster-a" || ev.To != "cluster-b" {
		t.Errorf("event = %+v", ev.Batch)
	}
}

func TestReadOnlyAndSingleStepBatchesDoNotNotify(t *testing.T) {
	f := newFixture(t)
	for i, actions := range [][]contract.Action{
		{contract.ActionFacts, contract.ActionVerify},
		{contract.ActionJoin},
		{contract.ActionReset},
	} {
		b, err := f.srv.batches.create(BatchSpec{ID: string(rune('a' + i)), Concurrency: 1, Actions: actions,
			Nodes: []batchNode{{MachineID: "m", Name: "n"}}})
		if err != nil {
			t.Fatal(err)
		}
		b.setNodeState(f.srv.batches, batchNode{MachineID: "m"}, "done", "")
		if _, ok := batchNotification(b, time.Now()); ok {
			t.Errorf("actions %v must not notify", actions)
		}
	}
}

func TestMetricsExposeNotificationBacklog(t *testing.T) {
	f, _ := wecomFixture(t)
	body := f.srv.renderMetrics()
	for _, want := range []string{
		`nodeferry_notify_pending{channel="wecom"} 0`,
		`nodeferry_notify_failed{channel="wecom"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics miss %q", want)
		}
	}
}

// `hub serve` 走 Run 而不是 ServeListener：投递器必须在这条生产路径上也启动。
func TestProductionRunDeliversNotifications(t *testing.T) {
	f, messages := wecomFixture(t)
	f.stopServe()
	f.srv.grpcSrv, f.srv.submitSrv = nil, nil // 夹具起过的服务端已停，重建
	dir, err := os.MkdirTemp("/tmp", "nf")    // unix socket 路径长度有限
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f.srv.cfg.Listen = rolecfg.Listen{Address: "127.0.0.1"} // 端口 0：随机
	f.srv.submitPath = filepath.Join(dir, "s")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.srv.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	ev := notify.NewEvent(time.Now(), notify.Batch{ID: "b1", Nodes: []notify.Node{{Name: "n", Result: notify.Switched}}})
	if err := f.srv.sender.Enqueue(ev); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(messages()) == 1 }, "delivery through Run")
}
