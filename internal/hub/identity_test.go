package hub

import (
	"context"
	"fmt"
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
		t.Fatalf("dial failed: %v", err)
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
	f.onlineWithIdentity(t, nil) // the connection reported a full cluster-a member
	if got := f.status(t, false).GetNodes()[0].GetCluster(); got != "cluster-a" {
		t.Fatalf("precondition: membership should be cluster-a, got %q", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := f.identityClient(t, ctx)

	// 搬完之后：同一台机器在**同一条会话上**重新声明一次（新的采集时刻 + 新集群的 CA/代理）。
	moved := f.movedMember()
	resp, err := client.ReportIdentity(ctx, &wire.IdentityReport{MachineId: testMachineID, Identity: wireIdentityOf(moved)})
	if err != nil {
		t.Fatalf("ReportIdentity failed: %v", err)
	}
	if !resp.GetAccepted() {
		t.Fatal("the updated digest must be accepted")
	}

	// 所有消费者（status / nodes / movable / 缺省 --from 的推断）都读同一份归属，
	// 所以这一格变了，它们全都跟着变——这正是"只修一处"的原因。
	node := f.status(t, false).GetNodes()[0]
	if node.GetCluster() != "cluster-b" || node.GetMembership() != string(contract.MembershipAssigned) {
		t.Fatalf("after re-declaring, membership should follow to cluster-b, got %s / %s", node.GetCluster(), node.GetMembership())
	}
	if node.GetIdentityAtUnix() != moved.CollectedAt.Unix() {
		t.Fatalf("collection time on the view = %d, expected %d (the display layer must show how fresh this snapshot is)",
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
		t.Fatalf("ReportIdentity failed: %v", err)
	}

	// 乱序与重试都会把旧摘要送到：它是合法请求，只是**不该被采纳**。
	stale := f.member(nil) // collection time = fixture now, older than the one above
	resp, err := client.ReportIdentity(ctx, &wire.IdentityReport{MachineId: testMachineID, Identity: wireIdentityOf(stale)})
	if err != nil {
		t.Fatalf("a stale digest must not fail with an RPC error (it did nothing wrong): %v", err)
	}
	if resp.GetAccepted() {
		t.Fatal("a stale digest must not overwrite a newer one: this is exactly the bug being fixed")
	}
	if got := f.status(t, false).GetNodes()[0].GetCluster(); got != "cluster-b" {
		t.Fatalf("membership was pulled back by a stale digest: %q", got)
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
			name:     "claimed machine-id does not match the certificate (identity follows the certificate)",
			req:      &wire.IdentityReport{MachineId: strings.Repeat("f", 32), Identity: wireIdentityOf(good)},
			wantCode: codes.PermissionDenied,
		},
		{
			name:     "machine-id is not a valid form",
			req:      &wire.IdentityReport{MachineId: "not-a-machine-id", Identity: wireIdentityOf(good)},
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "no identity digest included (this declaration has no content)",
			req:      &wire.IdentityReport{MachineId: testMachineID},
			wantCode: codes.InvalidArgument,
		},
		{
			name: "digest included but no collection time (cannot do monotonic merge)",
			req: &wire.IdentityReport{MachineId: testMachineID,
				Identity: &wire.NodeIdentity{CaFingerprint: good.CAFingerprint}},
			wantCode: codes.InvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.ReportIdentity(ctx, tc.req); status.Code(err) != tc.wantCode {
				t.Fatalf("error code = %v (%v), expected %v", status.Code(err), err, tc.wantCode)
			}
		})
	}

	// 被拒的声明一律不改视图：这里必须还是 Hello 报的那一份。
	if got := f.status(t, false).GetNodes()[0].GetCluster(); got != "cluster-a" {
		t.Fatalf("a rejected declaration must not change the view; membership is %q", got)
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
		t.Fatalf("Submit must not fail with an RPC error: %v", err)
	}
	if resp.GetAccepted() != 1 {
		t.Fatalf("this one should be accepted: %+v", resp)
	}

	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.Identity.CAFingerprint == fresh.CAFingerprint
	}, "waiting for the facts receipt to merge identity into the online view")

	if got := f.status(t, false).GetNodes()[0].GetCluster(); got != "cluster-b" {
		t.Fatalf("identity in the facts receipt should move membership to cluster-b, got %q", got)
	}
}

// identityLogText 的短列表输出锁定为改动前的格式（逐字节）。
func TestIdentityLogTextShortListUnchanged(t *testing.T) {
	in := &wire.NodeIdentity{
		CaFingerprint:   "abc",
		KubeletConf:     true,
		ClientCertCn:    "system:node:n1",
		ProxyUpstreams:  []string{"192.0.2.1", "192.0.2.2"},
		JoinSpecPresent: true,
	}
	want := "ca=abc kubeletConf=true clientCert=true upstreams=192.0.2.1,192.0.2.2 joinSpec=true"
	if got := identityLogText(in); got != want {
		t.Fatalf("identityLogText =\n %q\nwant\n %q", got, want)
	}
}

// 1000 个上游的列表不许整条写进日志：upstreams 段有上限（512 字节），超出以 …(+N more) 标明。
// N 必须与省略的元素个数一致（已显示 + N == 1000）。
func TestIdentityLogTextCapsLongUpstreamList(t *testing.T) {
	ups := make([]string, 1000)
	for i := range ups {
		ups[i] = fmt.Sprintf("10.%d.%d.%d", i/65536%256, i/256%256, i%256)
	}
	got := identityLogText(&wire.NodeIdentity{ProxyUpstreams: ups})
	const head, tail = "upstreams=", " joinSpec="
	i, j := strings.Index(got, head), strings.Index(got, tail)
	if i < 0 || j < i {
		t.Fatalf("log text lost its upstreams/joinSpec fields: %q", got)
	}
	list := got[i+len(head) : j]
	if len(list) > 512+len("\u2026(+1000 more)") {
		t.Fatalf("upstreams segment is %d bytes, want <= 512 plus the marker", len(list))
	}
	k := strings.Index(list, "\u2026(+")
	if k < 0 {
		t.Fatalf("truncated list has no …(+N more) marker: %q", list)
	}
	shown := strings.Count(list[:k], ",") + 1
	var more int
	if _, err := fmt.Sscanf(list[k:], "\u2026(+%d more)", &more); err != nil {
		t.Fatalf("marker unparsable in %q: %v", list[k:], err)
	}
	if shown+more != len(ups) {
		t.Fatalf("shown %d + marker %d != %d upstreams", shown, more, len(ups))
	}
}
