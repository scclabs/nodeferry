package hub

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/wire"
)

// healthyGateFacts 返回一套满足全量 gate.Fails 的健康节点事实（默认属于源集群 cluster-a）。
func healthyGateFacts() nodefacts.Facts {
	return nodefacts.Facts{
		Hostname:          testName,
		DiskFreeMB:        40960,
		KubeletVersion:    "v1.36.4",
		ContainerdVersion: "2.1.4",
		CAFingerprint:     strings.Repeat("a", 64),
		KubeletConf:       true,
		ClientCertCN:      "system:node:" + testName,
		KubeletState:      "active",
		ProxyUpstreams:    []string{"192.0.2.1"},
		Env: nodefacts.EnvFacts{
			CgroupVersion:  "cgroup2fs",
			KernelRelease:  "5.15.0-119-generic",
			SwapOn:         0,
			NftOK:          true,
			HostResolvable: true,
			Sysctl: map[string]string{
				"net.ipv4.ip_forward":                 "1",
				"net.bridge.bridge-nf-call-iptables":  "1",
				"net.bridge.bridge-nf-call-arptables": "1",
				"net.bridge.bridge-nf-call-ip6tables": "1",
				"kernel.keys.root_maxbytes":           "25000000",
				"kernel.keys.root_maxkeys":            "1000000",
				"kernel.panic":                        "10",
				"kernel.panic_on_oops":                "1",
				"vm.overcommit_memory":                "1",
				"vm.panic_on_oom":                     "0",
			},
			ContainerdActive:        true,
			ContainerdEnabled:       true,
			ContainerdSystemdCgroup: true,
			ContainerdConfigPath:    "/etc/containerd/certs.d",
			ContainerdRunc:          "/usr/local/bin/runc",
			RuncOK:                  true,
			RegistryMirror:          true,
			CNIBins:                 []string{"cilium-cni", "portmap", "host-local", "loopback", "bridge"},
			CNIConfDir:              true,
			ProxyManifest:           true,
			ProxyImage:              "nginx:1.30.1-alpine",
			ProxyImageLocal:         "1",
			KubeletConfig:           true,
			KubeletClientCAFile:     "/etc/kubernetes/ssl/ca.crt",
			KubeadmVersion:          "v1.36.4",
			KubeletCgroupDriver:     "systemd",
			ProtectKernelDefaults:   true,
			PkiLayout:               "/etc/kubernetes/ssl",
			KubeletEnv:              true,
			KubeletUnitBin:          "/usr/local/bin/kubelet",
		},
	}
}

// journaledPrepAgent 模拟带本地 Journal 幂等回放的 agent：
// 相同 ActionID 再次到达时直接回放上次结果（用于验证 post-prep facts 必须用不撞车的 BatchID）；
// 当 prep 执行时可选地将节点事实更新为“已修复”或保持不变。
type journaledPrepAgent struct {
	mu           sync.Mutex
	facts        nodefacts.Facts
	onPrep       func(*nodefacts.Facts)
	failPostPrep error
	journal      map[string][]byte
	calls        map[contract.Action]int
	factsIDs     []string
	order        []contract.Action
}

func newJournaledPrepAgent(initial nodefacts.Facts, onPrep func(*nodefacts.Facts)) *journaledPrepAgent {
	return &journaledPrepAgent{
		facts:   initial,
		onPrep:  onPrep,
		journal: map[string][]byte{},
		calls:   map[contract.Action]int{},
	}
}

func (a *journaledPrepAgent) RunAction(_ context.Context, req contract.Envelope) ([]byte, error) {
	if _, err := contract.DecodeArgs(req.Action, req.Payload); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if cached, ok := a.journal[req.ActionID]; ok {
		return cached, nil
	}
	a.calls[req.Action]++
	a.order = append(a.order, req.Action)
	var (
		out []byte
		err error
	)
	switch req.Action {
	case contract.ActionFacts:
		a.factsIDs = append(a.factsIDs, req.ActionID)
		if a.calls[contract.ActionPrep] > 0 && a.failPostPrep != nil {
			return nil, a.failPostPrep
		}
		out, err = contract.EncodeResult(req.Action, a.facts)
	case contract.ActionPrep:
		if a.onPrep != nil {
			a.onPrep(&a.facts)
		}
		out, err = contract.EncodeResult(req.Action, contract.PrepResult{})
	case contract.ActionCutover:
		out, err = contract.EncodeResult(req.Action, contract.CutoverResult{})
	case contract.ActionJoin:
		out, err = contract.EncodeResult(req.Action, contract.JoinResult{})
	case contract.ActionVerify:
		out, err = contract.EncodeResult(req.Action, contract.VerifyResult{})
	default:
		return nil, errors.New("unexpected action")
	}
	if err != nil {
		return nil, err
	}
	a.journal[req.ActionID] = out
	return out, nil
}

func (a *journaledPrepAgent) callCount(act contract.Action) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls[act]
}

func (a *journaledPrepAgent) recordedFactsIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.factsIDs...)
}

func stubPrepGateDeps(f *fixture) *fakeTokenWriter {
	tw := stubTokenWriter(f)
	stubRuntimeFetch(f)
	stubSourceCluster(f)
	f.srv.sourcePods = func(string) (podReader, error) { return fakePods{}, nil }
	f.srv.nodePruner = func(string) (nodePruneClient, error) { return &fakePruner{cilium: map[string]bool{}}, nil }
	return tw
}

// TestPrepFixesGateIssuesAndPostPrepVerificationPasses 验证：
// 节点初始 SwapOn=1 且 RegistryMirror=false，走含 prep 的默认流水线时：
// 1) 决策拍放行进入 prep；
// 2) prep 修复事实后，hub 以独立 ActionID 重采新鲜 facts 并过全量门禁复核；
// 3) 复核通过后顺利走完 cutover -> join -> verify，批次 succeeded，且不污染对外动作列表。
func TestPrepFixesGateIssuesAndPostPrepVerificationPasses(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	initial := healthyGateFacts()
	initial.Env.SwapOn = 1
	initial.Env.RegistryMirror = false

	agent := newJournaledPrepAgent(initial, func(cur *nodefacts.Facts) {
		cur.Env.SwapOn = 0
		cur.Env.RegistryMirror = true
	})
	f.connectAgent(t, ctx, agent)
	tw := stubPrepGateDeps(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY},
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("batch should succeed after prep fixes swap and mirror, got %q (%+v)", snap.GetState(), snap.GetNodes())
	}
	if n := snap.GetNodes()[0]; n.GetState() != "done" {
		t.Fatalf("node state = %q, want done (reason=%q)", n.GetState(), n.GetReason())
	}

	// 决策拍首采 + prep 后复核采：应使用两个不同的 ActionID，避免触发本地 Journal 回放旧脏 facts。
	ids := agent.recordedFactsIDs()
	if len(ids) != 2 {
		t.Fatalf("facts should be dispatched twice (decision + post-prep), got %d (%v)", len(ids), ids)
	}
	if ids[0] == ids[1] {
		t.Fatalf("post-prep facts reused decision actionId %q: agent journal would replay stale pre-prep facts", ids[0])
	}

	// 完整流水线每个动作各跑一次。
	for _, act := range []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin, contract.ActionVerify} {
		if got := agent.callCount(act); got != 1 {
			t.Fatalf("%s callCount = %d, want 1", act, got)
		}
	}
	// 对外展示的动作列表里不应多出内部 post-prep facts 记录（仅有决策拍的 1 条 facts）。
	var factsShown int
	for _, a := range snap.GetNodes()[0].GetActions() {
		if a.GetAction() == wire.Action_FACTS {
			factsShown++
		}
	}
	if factsShown != 1 {
		t.Fatalf("batch progress should show 1 facts action (not pollute with internal post-prep verify), got %d", factsShown)
	}
	created, _ := tw.tokens()
	if len(created) != 1 {
		t.Fatalf("expected 1 bootstrap token created for cutover, got %d", len(created))
	}
}

// TestPostPrepGateStillFailingStopsBeforeWindow 验证：
// 节点初始 SwapOn=1，prep 执行后节点依然 SwapOn=1（未能修好）：
// prep 后的全量门禁复核必须将其拦下，批次 failed，且 cutover 不派发、不签发 Bootstrap Token、B 段熔断器计数为 0。
func TestPostPrepGateStillFailingStopsBeforeWindow(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	initial := healthyGateFacts()
	initial.Env.SwapOn = 1

	// prep 执行但不改变 SwapOn（模拟未能收敛）。
	agent := newJournaledPrepAgent(initial, nil)
	f.connectAgent(t, ctx, agent)
	tw := stubPrepGateDeps(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("batch must fail when post-prep gate still fails, got %q", snap.GetState())
	}
	n := snap.GetNodes()[0]
	if n.GetState() != "failed" {
		t.Fatalf("node state = %q, want failed", n.GetState())
	}
	if !contains(n.GetReason(), "post-prep gate check still failed") || !contains(n.GetReason(), "swap") {
		t.Fatalf("node reason should explain post-prep gate failure with swap, got %q", n.GetReason())
	}
	if got := agent.callCount(contract.ActionPrep); got != 1 {
		t.Fatalf("prep callCount = %d, want 1", got)
	}
	if got := agent.callCount(contract.ActionCutover); got != 0 {
		t.Fatalf("cutover must not be dispatched when post-prep gate fails, got %d", got)
	}
	if got := agent.callCount(contract.ActionJoin); got != 0 {
		t.Fatalf("join must not be dispatched when post-prep gate fails, got %d", got)
	}
	if created, _ := tw.tokens(); len(created) != 0 {
		t.Fatalf("bootstrap token must not be created when blocked before window, got %v", created)
	}
	b, ok := f.srv.batches.get(snap.GetBatchId())
	if !ok {
		t.Fatalf("batch %s not found in registry", snap.GetBatchId())
	}
	if consecutive, tripped, _ := b.breaker.state(); consecutive != 0 || tripped {
		t.Fatalf("B-phase breaker must not count pre-window post-prep failures, got consecutive=%d tripped=%v", consecutive, tripped)
	}
}

// TestPostPrepFactsFailureStopsBeforeWindow 验证：
// prep 执行成功后，复核 facts 采集本身失败时，同样把节点置为 failed 且绝不进入窗口。
func TestPostPrepFactsFailureStopsBeforeWindow(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	initial := healthyGateFacts()
	initial.Env.SwapOn = 1

	agent := newJournaledPrepAgent(initial, func(cur *nodefacts.Facts) {
		cur.Env.SwapOn = 0
	})
	agent.failPostPrep = errors.New("read /proc/swaps failed")
	f.connectAgent(t, ctx, agent)
	tw := stubPrepGateDeps(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("batch must fail when post-prep facts fails, got %q", snap.GetState())
	}
	n := snap.GetNodes()[0]
	if n.GetState() != "failed" || !contains(n.GetReason(), "post-prep facts verification failed") {
		t.Fatalf("node state=%q reason=%q, expected failed with post-prep facts verification failed", n.GetState(), n.GetReason())
	}
	if got := agent.callCount(contract.ActionCutover); got != 0 {
		t.Fatalf("cutover must not be dispatched, got %d", got)
	}
	if created, _ := tw.tokens(); len(created) != 0 {
		t.Fatalf("bootstrap token must not be created, got %v", created)
	}
	b, _ := f.srv.batches.get(snap.GetBatchId())
	if consecutive, tripped, _ := b.breaker.state(); consecutive != 0 || tripped {
		t.Fatalf("breaker count must remain 0, got consecutive=%d tripped=%v", consecutive, tripped)
	}
}

// TestSwapOnBlockedAtDecisionWhenPrepWillNotRun 验证：
// 同一台 SwapOn=1 的节点，在不执行 prep 的场景（动作序列不含 prep，或节点已是 verify-only 裁掉了 prep）下，
// 决策拍走全量门禁直接以 gate failed 拦截，任何后续动作都不派发。
func TestSwapOnBlockedAtDecisionWhenPrepWillNotRun(t *testing.T) {
	cases := []struct {
		name    string
		facts   func() nodefacts.Facts
		actions []wire.Action
	}{
		{
			name: "actions without prep",
			facts: func() nodefacts.Facts {
				nf := healthyGateFacts()
				nf.Env.SwapOn = 1
				return nf
			},
			actions: []wire.Action{wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY},
		},
		{
			name: "verify-only node drops prep",
			facts: func() nodefacts.Facts {
				nf := healthyGateFacts()
				nf.CAFingerprint = testClusterBFingerprint
				nf.Env.SwapOn = 1
				return nf
			},
			actions: []wire.Action{wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			agent := newJournaledPrepAgent(tc.facts(), nil)
			f.connectAgent(t, ctx, agent)
			tw := stubPrepGateDeps(f)

			snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
				FromCluster: "cluster-a", ToCluster: "cluster-b",
				Nodes:   []string{testName},
				Actions: tc.actions,
			})
			if snap.GetState() != "failed" {
				t.Fatalf("batch must fail at decision gate, got %q", snap.GetState())
			}
			n := snap.GetNodes()[0]
			if n.GetState() != "failed" || !contains(n.GetReason(), "gate failed") || !contains(n.GetReason(), "swap") {
				t.Fatalf("node state=%q reason=%q, expected gate failed mentioning swap", n.GetState(), n.GetReason())
			}
			for _, act := range []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin, contract.ActionVerify} {
				if got := agent.callCount(act); got != 0 {
					t.Fatalf("%s must not be dispatched when decision gate rejects, got %d", act, got)
				}
			}
			if created, _ := tw.tokens(); len(created) != 0 {
				t.Fatalf("bootstrap token must not be created, got %v", created)
			}
			b, _ := f.srv.batches.get(snap.GetBatchId())
			if consecutive, tripped, _ := b.breaker.state(); consecutive != 0 || tripped {
				t.Fatalf("breaker count must remain 0, got consecutive=%d tripped=%v", consecutive, tripped)
			}
		})
	}
}

// TestHardPrerequisiteBlockedEvenWithPrep 验证：
// 不可由 prep 修复的硬伤（如 SwapOn=-1 或 containerd 未运行），即便动作序列含 prep，也在决策拍直接拦截。
func TestHardPrerequisiteBlockedEvenWithPrep(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	initial := healthyGateFacts()
	initial.Env.SwapOn = -1

	agent := newJournaledPrepAgent(initial, nil)
	f.connectAgent(t, ctx, agent)
	tw := stubPrepGateDeps(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("batch must fail for unreadable swap even with prep, got %q", snap.GetState())
	}
	n := snap.GetNodes()[0]
	if !contains(n.GetReason(), "gate failed") || !contains(n.GetReason(), "cannot read swap state") {
		t.Fatalf("node reason = %q, expected gate failed for unreadable swap", n.GetReason())
	}
	for _, act := range []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin} {
		if got := agent.callCount(act); got != 0 {
			t.Fatalf("%s must not be dispatched, got %d", act, got)
		}
	}
	if created, _ := tw.tokens(); len(created) != 0 {
		t.Fatalf("bootstrap token must not be created, got %v", created)
	}
}
