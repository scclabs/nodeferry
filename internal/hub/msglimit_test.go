package hub

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件验证节点面的**显式消息大小上限**（contract.MaxNodeMessageBytes）在 hub 服务端真的生效：
// 超限的消息被拒（ResourceExhausted），略小于上限的合法消息照常通过。
//
// 为什么走生产路径（真的 GRPCServer + 真的 mTLS，只把监听器换成 bufconn）：上限是
// grpc.NewServer 的一个选项，另起一个"测试专用服务端"测的就是另一个对象——选项可能刚好
// 加在没被用到的那一侧，而测试仍然全绿。

// oversizedProgressReport 造一条 ReportState 请求，其**总序列化大小**为 total 字节
// （用结果载荷补足）。选 ReportState 是因为它天然可以接近上限：进度里就带动作结果。
func oversizedProgressReport(t *testing.T, total int) *wire.ReportStateRequest {
	t.Helper()
	base := &wire.ReportStateRequest{
		MachineId: testMachineID,
		States: []*wire.ActionState{{
			ActionId: "b-limits/" + testMachineID + "/facts",
			Action:   wire.Action_FACTS,
			// 用"正在执行"而不是"成功"：这条用例只关心传输层，不制造任何终态让对账动起来。
			State:         string(contract.StateRunning),
			UpdatedAtUnix: 1,
		}},
	}
	overhead := proto.Size(base)
	if total <= overhead {
		t.Fatalf("target size %d is not larger than the request overhead %d", total, overhead)
	}
	// 长度前缀本身也占字节（可变长 varint），所以补足量要迭代几次才能落到精确的 total。
	pad := total - overhead
	for i := 0; i < 8; i++ {
		base.States[0].Result = []byte(strings.Repeat("x", pad))
		if got := proto.Size(base); got == total {
			break
		}
		pad += total - proto.Size(base)
	}
	if got := proto.Size(base); got != total {
		t.Fatalf("constructed request is %d bytes, want %d", got, total)
	}
	return base
}

// TestAgentChannelServerRejectsOversizedMessage 是"服务端接收"那一侧的用例。
func TestAgentChannelServerRejectsOversizedMessage(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kp, certPEM := f.enrolled(t, ctx)
	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	client := wire.NewNodeAgentClient(conn)

	// 先 Hello：ReportState 要求会话已在在线视图里（这不是本用例要验的东西）。
	if resp, err := client.Hello(ctx, helloRequest()); err != nil || !resp.GetAccepted() {
		t.Fatalf("Hello failed: %v %+v", err, resp)
	}

	// 1) 略小于上限：合法报文必须通过。留 64 KiB 余量，避免把"刚好等于"这种边界
	//    当成通过的标准（gRPC 的判据是 > max，等于仍然通过，但这里不依赖那个细节）。
	nearLimit := oversizedProgressReport(t, contract.MaxNodeMessageBytes-64*1024)
	if resp, err := client.ReportState(ctx, nearLimit); err != nil {
		t.Fatalf("a %d-byte progress report (limit %d) must pass, got: %v",
			proto.Size(nearLimit), contract.MaxNodeMessageBytes, err)
	} else if !resp.GetAccepted() {
		t.Fatalf("near-limit report was not accepted: %+v", resp)
	}

	// 2) 超过上限：服务端在解析之前就拒。
	tooBig := oversizedProgressReport(t, contract.MaxNodeMessageBytes+64*1024)
	_, err = client.ReportState(ctx, tooBig)
	if code := status.Code(err); code != codes.ResourceExhausted {
		t.Fatalf("a %d-byte message (limit %d) must be rejected with ResourceExhausted, got code %v (%v)",
			proto.Size(tooBig), contract.MaxNodeMessageBytes, code, err)
	}
}
