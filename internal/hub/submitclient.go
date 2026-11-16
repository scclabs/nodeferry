package hub

import (
	"context"
	"fmt"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是提交面的**客户端**一侧：CLI（切片1 的排障入口）与 U4 的 move 都用它。
//
// 只有一个实现是刻意的：move 将来要做的"连上、提交、看进度"就是这三步，如果 CLI
// 先写一份、move 再写一份，两份一定会在重试、超时、错误翻译上分叉——而调用方退出码
// 正是建立在这些细节上的（契约 §6）。

// submitDialTimeout 是"提交面在不在"这个问题的等待上限（与 status 命令同一口径）。
const submitDialTimeout = 2 * time.Second

// unixClientCreds 是提交面的客户端凭据：unix socket 上没有 TLS，
// 但 gRPC 仍要求一个 TransportCredentials 实现。
//
// 这里**不做任何校验**：uid 断言是服务端用内核给的凭据做的（客户端说什么都不算数）。
// 客户端的 ClientHandshake 只负责把连接原样返回，并挂上一个"这条链路是 unix"的标记。
type unixClientCreds struct{}

func (unixClientCreds) ClientHandshake(ctx context.Context, _ string, conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return conn, unixAuthInfo{uid: -1, addr: conn.RemoteAddr().String()}, nil
}

func (unixClientCreds) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, fmt.Errorf("submit-plane client does not perform server-side handshake")
}

func (unixClientCreds) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: "unix", SecurityVersion: "1"}
}

func (unixClientCreds) Clone() credentials.TransportCredentials { return unixClientCreds{} }

func (unixClientCreds) OverrideServerName(string) error { return nil }

// DialSubmit 连上提交面。
//
// 失败时返回的错误文本就是"运维要照做的那句话"：socket 不存在 = hub 没跑；
// 连接被拒 = 有文件但没人监听（上次崩溃的残留）。两者处置不同，因此必须分开说。
func DialSubmit(ctx context.Context, socketPath string) (*grpc.ClientConn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, submitDialTimeout)
	defer cancel()
	conn, err := grpc.NewClient("passthrough:///unix",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		}),
		grpc.WithTransportCredentials(unixClientCreds{}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to construct submit-plane connection (%s): %w", socketPath, err)
	}
	// 主动做一次连通性探测：`NewClient` 是惰性的，不探的话"hub 没在跑"会等到第一次
	// RPC 才暴露，而调用方那时已经在准备参数、打印进度了——退出码 4 必须尽早出现。
	probeCtx, cancelProbe := context.WithTimeout(dialCtx, submitDialTimeout)
	defer cancelProbe()
	if _, err := wire.NewHubSubmitClient(conn).Status(probeCtx, &wire.StatusRequest{}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("cannot reach hub submit plane %s: %w", socketPath, err)
	}
	return conn, nil
}
