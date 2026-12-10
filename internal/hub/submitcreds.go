package hub

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

// 本文件是提交面的鉴权（契约 contract-submit.md §1）：**对端 uid == hub 进程的 uid**。
//
// 为什么不复用 agent 那条线的证书：这条链路上要回答的问题只有一个——"调用方是不是
// 这台机器上能读这个 0600 socket 的那个 uid"。证书回答的是"对端是谁"，它更强，
// 但更强的那部分在这里没有对象：能连上这个 socket 的进程本来就已经是同一个 uid。
// 真正的风险是"把提交面暴露到网络上"，防它靠的是"不做远程入口"这一条。
//
// uid 从**内核**取（SO_PEERCRED / LOCAL_PEERCRED），不是对端自报的字段：
// 自报的 uid 等于没有鉴权。因此本文件按平台分实现（peercred_*.go），
// 不支持的平台直接拒绝——"看起来能用但不校验"是最坏的一种兼容。

// unixCreds 是提交面的 TransportCredentials：握手时做 uid 断言。
//
// 为什么做成 credentials 而不是拦截器：gRPC 的拦截器拿不到底层连接，
// 而 uid 只能从底层 socket 取。放在握手里还有第二个好处——不匹配的连接**根本建立不起来**，
// 不必让每一个 RPC 各自记得检查。
type unixCreds struct{}

func (unixCreds) ClientHandshake(context.Context, string, net.Conn) (net.Conn, credentials.AuthInfo, error) {
	// 本进程只用服务端一侧；客户端（move）有自己的实现路径（U4）。
	return nil, nil, fmt.Errorf("submit-plane server does not perform client-side handshake")
}

// peerUIDOf 是握手取对端 uid 的入口：生产上就是平台实现 peerUID；测试替换它来模拟异 uid 的对端。
var peerUIDOf = peerUID

func (unixCreds) ServerHandshake(rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	uid, err := peerUIDOf(rawConn)
	if err != nil {
		_ = rawConn.Close()
		return nil, nil, fmt.Errorf("failed to get peer uid of submit plane; rejecting connection (cannot allow when the caller identity cannot be confirmed): %w", err)
	}
	self := os.Getuid()
	if uid != self {
		_ = rawConn.Close()
		return nil, nil, fmt.Errorf("submit plane only accepts callers with the same uid as this process: peer uid=%d, hub uid=%d (peer address %s)",
			uid, self, rawConn.RemoteAddr())
	}
	return rawConn, unixAuthInfo{uid: uid, addr: rawConn.RemoteAddr().String()}, nil
}

func (unixCreds) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: "unix", SecurityVersion: "1"}
}

func (unixCreds) Clone() credentials.TransportCredentials { return unixCreds{} }

// OverrideServerName 是 credentials 接口要求的空实现：unix socket 没有"服务器名"，
// 目标就是那条路径本身。
func (unixCreds) OverrideServerName(string) error { return nil }

// unixAuthInfo 是握手后挂在连接上的身份信息（供审计日志读取）。
type unixAuthInfo struct {
	uid  int
	addr string
}

func (a unixAuthInfo) AuthType() string { return "unix-peercred" }

// String 让审计日志里能看到"谁"。
func (a unixAuthInfo) String() string { return "uid=" + strconv.Itoa(a.uid) + " addr=" + a.addr }

// peerUnixInfo 从 ctx 里取调用方 uid 与地址，用于审计留痕（契约 §3.3）。
func peerUnixInfo(ctx context.Context) (uid, addr string) {
	// 进程内的定时器提交没有 gRPC peer：审计里要能区分"人"与"定时器"，
	// 不能都落成 unknown。
	if isSchedulerCtx(ctx) {
		return "scheduler", "in-process"
	}
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "unknown", ""
	}
	addr = ""
	if p.Addr != nil {
		addr = p.Addr.String()
	}
	if info, ok := p.AuthInfo.(unixAuthInfo); ok {
		return strconv.Itoa(info.uid), addr
	}
	if p.AuthInfo != nil {
		return p.AuthInfo.AuthType(), addr
	}
	return "unknown", addr
}

type schedulerCtxKey struct{}

// withScheduler 标记这次提交来自 hub 内部的定时器，而不是某个本地用户。
func withScheduler(ctx context.Context) context.Context {
	return context.WithValue(ctx, schedulerCtxKey{}, true)
}

func isSchedulerCtx(ctx context.Context) bool {
	v, _ := ctx.Value(schedulerCtxKey{}).(bool)
	return v
}
