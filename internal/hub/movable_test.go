package hub

import (
	"context"
	"errors"
	corev1 "k8s.io/api/core/v1"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 资产视图（`nodes`）回答的问题比 `status` 尖锐：它说"这台能搬"。
// 说错的代价不对称——说"不能搬"最多多问一句，说"能搬"会让人在同一个窗口里去动机器。
// 因此这里逐条盯住：每条判据的通过与不通过、以及**判据读不到时只能是 unknown**。

// member 造一份"cluster-a 的完整成员"的身份摘要。
func (f *fixture) member(mut func(*nodefacts.Identity)) nodefacts.Identity {
	id := nodefacts.Identity{
		CollectedAt:    f.now,
		CAFingerprint:  strings.Repeat("a", 64),
		KubeletConf:    true,
		ClientCertCN:   "system:node:gpu-a1",
		ProxyUpstreams: []string{"192.0.2.1"},
	}
	if mut != nil {
		mut(&id)
	}
	return id
}

// onlineWithIdentity 把一台"cluster-a 的完整成员"摆进在线视图。
func (f *fixture) onlineWithIdentity(t *testing.T, mut func(*nodefacts.Identity)) {
	t.Helper()
	f.srv.sessions.hello(testMachineID, testName, "198.51.100.7:45678", "0.0.0-test", f.member(mut))
	f.srv.sessions.heartbeat(testMachineID)
	f.srv.sessions.attachChannel(testMachineID, contract.NewGRPCChannel(nil, "b-placeholder"))
}

// movable 取这台机器此刻的可迁移结论（走的是 `nodes` 用的那条路径）。
func (f *fixture) movable(t *testing.T, withMovable bool) (*wire.NodeStatus, string, string) {
	t.Helper()
	resp := f.status(t, withMovable)
	if len(resp.GetNodes()) != 1 {
		t.Fatalf("online view should have exactly 1 node, got %d", len(resp.GetNodes()))
	}
	n := resp.GetNodes()[0]
	return n, n.GetMovable(), n.GetMovableReason()
}

// status 直接调 Status（hub 侧唯一的查询实现）。
func (f *fixture) status(t *testing.T, withMovable bool) *wire.StatusResponse {
	t.Helper()
	resp, err := f.srv.Status(context.Background(), &wire.StatusRequest{WithMovable: withMovable})
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	return resp
}

func TestMovableYesWhenEverythingChecksOut(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)
	// 源集群里这台机器已经登记很久（≈ 30 小时 ≫ 默认 2 小时冷却期）。
	f.srv.sourceNodes = func(string) (nodeReader, error) {
		return fakeNodes{nodes: map[string]*corev1.Node{
			testName: nodeAt(testName, "198.51.100.7", f.now, 30*time.Hour),
		}}, nil
	}
	_, movable, reason := f.movable(t, true)
	if movable != MovableYes {
		t.Fatalf("movable = %q (%s), expected yes", movable, reason)
	}
	if !strings.Contains(reason, "cluster-a") {
		t.Errorf("the reason should name the owning cluster, got %q", reason)
	}
}

// TestMovableUnknownWhenInferredSourceHasNoRegistration 钉住"资产视图与提交面同判"。
//
// 现场（2026-11-15）：hub 手里的归属还是旧集群，而旧集群那条 Node 登记早在上一次搬离时就被清掉了。
// 提交面（readiness，缺省 --from 走推断）会整批拒绝，理由是"拿可能过期的归属去空读冷却判据"；
// 资产视图如果还说"能搬"，人就会拿一份 `nodes --movable` 出来的清单去提交，然后被拒——
// 表说能搬、命令说不行，两边都不可信了。所以这里必须是 unknown（判据读不到不能当通过）。
func TestMovableUnknownWhenInferredSourceHasNoRegistration(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil) // cluster-a 的完整成员
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodesAbsent{}, nil }

	_, movable, reason := f.movable(t, true)
	if movable != MovableUnknown {
		t.Fatalf("movable = %q (%s), expected unknown", movable, reason)
	}
	// 理由要能照做：点明矛盾（源集群里没有登记）、给出采集时刻与下一步。
	for _, want := range []string{"has no Node record for this machine", "identity summary", testName} {
		if !strings.Contains(reason, want) {
			t.Errorf("the reason should contain %q, got %q", want, reason)
		}
	}
}

func TestMovableNoForEveryBlocker(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f *fixture)
		want  string
		// inReason 是原因里必须出现的片段（判据被翻译成了同一句话）。
		inReason string
	}{
		{
			name: "offline",
			setup: func(t *testing.T, f *fixture) {
				f.srv.sessions.hello(testMachineID, testName, "", "0.0.0-test", f.member(nil))
				// 心跳"过期"：把判定窗口压到负数，比拨时钟干净（fixture 的 now 是固定值）。
				// 改的是 sessions 持有的那一份（视图算 Online 时用的是它）。
				f.srv.sessions.offlineAfter = -time.Second
			},
			want: MovableNo, inReason: "offline",
		},
		{
			name: "online but no action stream yet",
			setup: func(t *testing.T, f *fixture) {
				f.srv.sessions.hello(testMachineID, testName, "", "0.0.0-test", f.member(nil))
				f.srv.sessions.heartbeat(testMachineID)
			},
			want: MovableNo, inReason: "action stream",
		},
		{
			name: "membership unrecognized (old agent did not report identity)",
			setup: func(t *testing.T, f *fixture) {
				f.srv.sessions.hello(testMachineID, testName, "", "0.0.0-test", nodefacts.Identity{})
				f.srv.sessions.heartbeat(testMachineID)
				f.srv.sessions.attachChannel(testMachineID, contract.NewGRPCChannel(nil, "b-placeholder"))
			},
			want: MovableNo, inReason: "unknown",
		},
		{
			name: "identity incomplete (join halfway)",
			setup: func(t *testing.T, f *fixture) {
				f.onlineWithIdentity(t, func(id *nodefacts.Identity) { id.ClientCertCN = "" })
			},
			want: MovableNo, inReason: "identity incomplete",
		},
		{
			name: "migrating (inside the window)",
			setup: func(t *testing.T, f *fixture) {
				f.onlineWithIdentity(t, func(id *nodefacts.Identity) { id.JoinSpecPresent = true })
			},
			want: MovableNo, inReason: "migrating",
		},
		{
			name: "location unknown (unrecognized CA)",
			setup: func(t *testing.T, f *fixture) {
				f.onlineWithIdentity(t, func(id *nodefacts.Identity) {
					id.CAFingerprint = strings.Repeat("f", 64)
				})
			},
			want: MovableNo, inReason: "pending confirmation",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(t, f)
			_, movable, reason := f.movable(t, true)
			if movable != tc.want {
				t.Fatalf("movable = %q, expected %q (reason: %s)", movable, tc.want, reason)
			}
			if !strings.Contains(reason, tc.inReason) {
				t.Errorf("reason %q should contain %q: the display layer copies it verbatim", reason, tc.inReason)
			}
		})
	}
}

func TestMovableUnknownWhenCriterionUnreadable(t *testing.T) {
	// "读不到"有两种形态，两种都必须是 unknown：拿不到源集群的登记凭据，以及凭据可用但**这一台**
	// 读不出来（API 报错）。后者曾经被判成"否"（理由却写着"读不到"）——那只在拿不到凭据时才成立，
	// 而对外承诺是"冷却读不到时可迁移未知"。
	cases := []struct {
		name        string
		sourceNodes func(string) (nodeReader, error)
	}{
		{
			name:        "cannot get the source cluster's registered credentials",
			sourceNodes: func(string) (nodeReader, error) { return nil, errors.New("cluster API unreachable") },
		},
		{
			name: "credentials available, but this node cannot be read (API error)",
			sourceNodes: func(string) (nodeReader, error) {
				return fakeNodes{err: errors.New("API unreachable")}, nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.onlineWithIdentity(t, nil)
			f.srv.sourceNodes = tc.sourceNodes

			_, movable, reason := f.movable(t, true)
			if movable != MovableUnknown {
				t.Fatalf("movable when the criteria cannot be read = %q (%s), must be unknown: an unreadable criterion must not count as a pass", movable, reason)
			}
			if !strings.Contains(reason, "unreadable") {
				t.Errorf("the unknown reason must state unreadable, got %q", reason)
			}
		})
	}
}

func TestMovableNoDuringCooldown(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)
	// 源集群里这台刚被搬过来（1 分钟前）：冷却没过。
	f.srv.sourceNodes = func(string) (nodeReader, error) {
		return fakeNodes{nodes: map[string]*corev1.Node{
			testName: nodeAt(testName, "198.51.100.7", f.now, time.Minute),
		}}, nil
	}
	_, movable, reason := f.movable(t, true)
	if movable != MovableNo {
		t.Fatalf("movable during cooldown = %q (%s), expected no", movable, reason)
	}
	if !strings.Contains(reason, "cooldown") {
		t.Errorf("the cooldown reason should name the cooldown, got %q", reason)
	}
}

func TestMovableNoWhenAlreadyInRunningBatch(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodes{}, nil }
	if _, err := f.srv.batches.create(BatchSpec{
		ID:          "b-running",
		FromCluster: "cluster-a",
		ToCluster:   "cluster-b",
		Nodes:       []batchNode{{Entry: testName, MachineID: testMachineID, Name: testName}},
		Concurrency: 1,
	}); err != nil {
		t.Fatalf("failed to create batch: %v", err)
	}

	_, movable, reason := f.movable(t, true)
	if movable != MovableNo {
		t.Fatalf("movable in a running batch = %q (%s), expected no", movable, reason)
	}
	if !strings.Contains(reason, "batch") {
		t.Errorf("the reason should name the batch that holds it, got %q", reason)
	}
}

// TestStatusDoesNotJudgeMovable 盯住"status 不被集群 API 拖住"这条取舍。
//
// status 是"一眼看清 hub 现状"的命令。如果它顺带判可迁移，一次查询就会去逐台读集群 API：
// 某一套集群半死不活时，整张表会卡到超时——而那正是运维最需要看一眼现状的时候。
// 需要可迁移清单时用 `nodeferry nodes`（它显式要求判定）。
func TestStatusDoesNotJudgeMovable(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)
	reads := 0
	f.srv.sourceNodes = func(string) (nodeReader, error) {
		reads++
		return fakeNodes{}, nil
	}

	node, movable, _ := f.movable(t, false)
	if movable != "" {
		t.Errorf("status must not judge movability, got %q", movable)
	}
	if reads != 0 {
		t.Errorf("status must not read the cluster API (read %d times): it must stay \"see the state at a glance\"", reads)
	}
	if node.GetIdentityAtUnix() == 0 {
		t.Error("membership fields must still appear (they come from the agent's self-reported digest, not the cluster API)")
	}
}

// TestStatusCarriesIdentityFields 盯住 hub 侧那一段搬运：agent 自报的摘要要完整落到
// StatusResponse 上（`nodes`/`status` 的每一列都从这几个字段来）。
func TestStatusCarriesIdentityFields(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)
	node, _, _ := f.movable(t, false)

	for _, c := range []struct{ name, got, want string }{
		{"Cluster", node.GetCluster(), "cluster-a"},
		{"Membership", node.GetMembership(), string(contract.MembershipAssigned)},
		{"PointsTo", node.GetPointsTo(), "cluster-a"},
		{"MigratingFrom", node.GetMigratingFrom(), ""},
		{"MigratingTo", node.GetMigratingTo(), ""},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, expected %q", c.name, c.got, c.want)
		}
	}
	if !node.GetHasChannel() {
		t.Error("HasChannel should be true: the action stream is established")
	}
	if node.GetIdentityAtUnix() != f.now.Unix() {
		t.Errorf("digest collection time = %d, expected %d (display must note its time)",
			node.GetIdentityAtUnix(), f.now.Unix())
	}
	if f.status(t, false).GetHubStartedUnix() == 0 {
		t.Error("hub start time must be provided: it is the direct answer to \"why did the batch disappear\"")
	}
}

// TestMovableMigratingShowsBothEnds 验证搬家中那两头的名字（"maas→mlops"是运维真正要看的东西）。
func TestMovableMigratingShowsBothEnds(t *testing.T) {
	f := newFixture(t)
	// 身份还是 cluster-a 的，代理已经指向 cluster-b：搬了一半。
	f.onlineWithIdentity(t, func(id *nodefacts.Identity) {
		id.ProxyUpstreams = []string{"192.0.2.2"}
	})
	node, movable, reason := f.movable(t, true)
	if node.GetMembership() != string(contract.MembershipMigrating) {
		t.Fatalf("membership = %q, expected migrating", node.GetMembership())
	}
	if node.GetMigratingFrom() != "cluster-a" || node.GetMigratingTo() != "cluster-b" {
		t.Errorf("migration endpoints = %q→%q, expected cluster-a→cluster-b",
			node.GetMigratingFrom(), node.GetMigratingTo())
	}
	if movable != MovableNo {
		t.Errorf("migrating must not count as movable, got %q (%s)", movable, reason)
	}
}
