package hub

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 这组用例盯住 2026-11-15 真机那个坑：一台机器刚被 `move` 搬到 mlops，而 `status` / `nodes` 还说它
// 属于 maas、并且"可迁移=是"。根因不在判据，而在判据的**输入**——hub 手里的身份摘要是一份
// per-connection 的快照，只由 Hello 写入，搬完之后没有任何东西让它更新。
//
// 修法对应三条路，这里逐条钉住：
//  1. 会话中途重新声明（ReportIdentity）：按采集时刻**单调**合并，旧摘要不许盖新摘要；
//  2. facts 回执并入视图：`hub dispatch --action facts` 因此是一根手动刷新杠杆；
//  3. 声明本身要有纪律：身份以证书为准、没带采集时刻的声明不许当成"没有身份"。

// identityClient 开一条**真实 mTLS 连接**（入网一次），用来反复调 ReportIdentity。
//
// 走真实处理器与真实证书校验，而不是直接调方法：这条 RPC 要校验的第一件事就是"声明者是谁"，
// 绕过连接就把那件事一起绕过去了。
func (f *fixture) identityClient(t *testing.T, ctx context.Context) wire.NodeAgentClient {
	t.Helper()
	kp, certPEM := f.enrolled(t, ctx)
	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return wire.NewNodeAgentClient(conn)
}

// wireIdentityOf 把身份摘要转成线格式（Hello 与 ReportIdentity 上报的是同一个结构）。
func wireIdentityOf(id nodefacts.Identity) *wire.NodeIdentity {
	return &wire.NodeIdentity{
		CollectedAtUnix: id.CollectedAt.Unix(),
		CaFingerprint:   id.CAFingerprint,
		KubeletConf:     id.KubeletConf,
		ClientCertCn:    id.ClientCertCN,
		KubeletActive:   id.KubeletActive,
		ProxyUpstreams:  id.ProxyUpstreams,
		JoinSpecPresent: id.JoinSpecPresent,
	}
}

// movedMember 造一份"刚被搬到 cluster-b"的身份摘要：采集时刻比 fixture 的 now 晚，
// 因此按单调规则它一定能覆盖 Hello 时上报的那一份。
func (f *fixture) movedMember() nodefacts.Identity {
	return f.member(func(id *nodefacts.Identity) {
		id.CollectedAt = f.now.Add(time.Minute)
		id.CAFingerprint = strings.Repeat("b", 64)
		id.ProxyUpstreams = []string{"192.0.2.2"}
	})
}

func TestReportIdentityRefreshesTheOnlineView(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil) // 连接时上报的是 cluster-a 的完整成员
	if got := f.status(t, false).GetNodes()[0].GetCluster(); got != "cluster-a" {
		t.Fatalf("前置条件：归属应当是 cluster-a，实际 %q", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := f.identityClient(t, ctx)

	// 搬完之后：同一台机器在**同一条会话上**重新声明一次（新的采集时刻 + 新集群的 CA/代理）。
	moved := f.movedMember()
	resp, err := client.ReportIdentity(ctx, &wire.IdentityReport{MachineId: testMachineID, Identity: wireIdentityOf(moved)})
	if err != nil {
		t.Fatalf("ReportIdentity 失败：%v", err)
	}
	if !resp.GetAccepted() {
		t.Fatal("更新的摘要必须被采纳")
	}

	// 所有消费者（status / nodes / movable / 缺省 --from 的推断）都读同一份归属，
	// 所以这一格变了，它们全都跟着变——这正是"只修一处"的原因。
	node := f.status(t, false).GetNodes()[0]
	if node.GetCluster() != "cluster-b" || node.GetMembership() != string(contract.MembershipAssigned) {
		t.Fatalf("重新声明之后归属应当跟到 cluster-b，实际 %s / %s", node.GetCluster(), node.GetMembership())
	}
	if node.GetIdentityAtUnix() != moved.CollectedAt.Unix() {
		t.Fatalf("视图上的采集时刻 = %d，期望 %d（展示层要能看出这份快照有多新）",
			node.GetIdentityAtUnix(), moved.CollectedAt.Unix())
	}
}

func TestReportIdentityNeverLetsAnOlderSnapshotWin(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := f.identityClient(t, ctx)

	moved := f.movedMember()
	if _, err := client.ReportIdentity(ctx, &wire.IdentityReport{MachineId: testMachineID, Identity: wireIdentityOf(moved)}); err != nil {
		t.Fatalf("ReportIdentity 失败：%v", err)
	}

	// 乱序与重试都会把旧摘要送到：它是合法请求，只是**不该被采纳**。
	stale := f.member(nil) // 采集时刻 = fixture 的 now，比上面那份旧
	resp, err := client.ReportIdentity(ctx, &wire.IdentityReport{MachineId: testMachineID, Identity: wireIdentityOf(stale)})
	if err != nil {
		t.Fatalf("旧摘要不该以 RPC 错误失败（它没做错什么）：%v", err)
	}
	if resp.GetAccepted() {
		t.Fatal("旧摘要不许覆盖新摘要：这正是这次要修的病")
	}
	if got := f.status(t, false).GetNodes()[0].GetCluster(); got != "cluster-b" {
		t.Fatalf("归属被旧摘要拉回去了：%q", got)
	}
}

func TestReportIdentityRejectsLiesAndEmptyDeclarations(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := f.identityClient(t, ctx)
	good := f.movedMember()

	cases := []struct {
		name     string
		req      *wire.IdentityReport
		wantCode codes.Code
	}{
		{
			name:     "声称的 machine-id 与证书不一致（身份以证书为准）",
			req:      &wire.IdentityReport{MachineId: strings.Repeat("f", 32), Identity: wireIdentityOf(good)},
			wantCode: codes.PermissionDenied,
		},
		{
			name:     "machine-id 不是合法形态",
			req:      &wire.IdentityReport{MachineId: "not-a-machine-id", Identity: wireIdentityOf(good)},
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "没带身份摘要（这次声明没有内容）",
			req:      &wire.IdentityReport{MachineId: testMachineID},
			wantCode: codes.InvalidArgument,
		},
		{
			name: "带了摘要却没带采集时刻（没法做单调合并）",
			req: &wire.IdentityReport{MachineId: testMachineID,
				Identity: &wire.NodeIdentity{CaFingerprint: good.CAFingerprint}},
			wantCode: codes.InvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.ReportIdentity(ctx, tc.req); status.Code(err) != tc.wantCode {
				t.Fatalf("错误码 = %v（%v），期望 %v", status.Code(err), err, tc.wantCode)
			}
		})
	}

	// 被拒的声明一律不改视图：这里必须还是 Hello 报的那一份。
	if got := f.status(t, false).GetNodes()[0].GetCluster(); got != "cluster-a" {
		t.Fatalf("被拒的声明不许改视图，实际归属 %q", got)
	}
}

// TestFactsReceiptRefreshesTheOnlineView 钉住第二条路：facts 的结果里已经带着归属判据的全部输入，
// 因此它一回来就该并进在线视图——`nodeferry hub dispatch --action facts` 就是那根手动刷新杠杆。
func TestFactsReceiptRefreshesTheOnlineView(t *testing.T) {
	f := newFixture(t)
	fresh := f.movedMember()
	f.onlineRealAgentWith(t, nil, fakeHandlers{facts: nodefacts.Facts{
		CollectedAt:    fresh.CollectedAt,
		CAFingerprint:  fresh.CAFingerprint,
		KubeletConf:    fresh.KubeletConf,
		ClientCertCN:   fresh.ClientCertCN,
		KubeletState:   "active",
		ProxyUpstreams: fresh.ProxyUpstreams,
	}})
	// 源集群那侧没有登记（刚搬完的正常现场），这样批次只受"归属推断"这一条判据约束。
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodesAbsent{}, nil }

	resp, err := f.srv.Submit(context.Background(), &wire.SubmitRequest{
		ToCluster: "cluster-b", Nodes: []string{testName}, Actions: []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit 不该以 RPC 错误失败：%v", err)
	}
	if resp.GetAccepted() != 1 {
		t.Fatalf("这一台应当被受理：%+v", resp)
	}

	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.Identity.CAFingerprint == fresh.CAFingerprint
	}, "等待 facts 回执把身份并进在线视图")

	if got := f.status(t, false).GetNodes()[0].GetCluster(); got != "cluster-b" {
		t.Fatalf("facts 回执里的身份应当让归属跟到 cluster-b，实际 %q", got)
	}
}
