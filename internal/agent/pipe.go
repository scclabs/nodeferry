package agent

import (
	"io"

	"google.golang.org/grpc"

	"github.com/scclabs/nodeferry/internal/wire"
)

// Pipe 是 agent 侧对 hub 的连接面：六个 RPC 的调用入口，外加"我这一侧关掉这条连接"。
//
// 为什么要有这个接口（而不是直接用 wire.NodeAgentClient + *grpc.ClientConn）：
// 它落在**进程边界**上（开发计划 §9 的例外条款）——真实实现是一条 mTLS 连接，
// 测试里则是挂在 bufconn 上的假 hub。没有它，agent 的 Run 就必须依赖"真的有个 hub 在监听"，
// 于是断连、重连、拒绝准入这些路径一条都测不了。
//
// 注意：Pipe 只管"连上了能发 RPC"，不管"对面是谁"。信任锚与指纹校验在 Dial 里，
// 因为那是 tls.Config 的事（契约 §2.2 禁止跳过）。
type Pipe interface {
	wire.NodeAgentClient
	io.Closer
}

// connPipe 把 *grpc.ClientConn 包成 Pipe。
//
// 必须显式包一层：grpc.ClientConn 的 Close 签名是 func() error，而 io.Closer 要求 Close() error；
// 更关键的是嵌入 *grpc.ClientConn 会把它的 Unimplemented... 之类方法一起带进来，
// 接口的满足关系就不再是"我实现了这七个方法"，而是"我恰好嵌入了某个版本的 ClientConn"。
// 显式转发之后，加 RPC 忘改这里会在编译期报出来。
type connPipe struct {
	conn *grpc.ClientConn
	wire.NodeAgentClient
}

// newConnPipe 绑定一条 gRPC 连接。
func newConnPipe(conn *grpc.ClientConn) Pipe {
	return &connPipe{conn: conn, NodeAgentClient: wire.NewNodeAgentClient(conn)}
}

// Close 关掉底层连接（进程退出、换证书重连、测试收尾都走它）。
func (p *connPipe) Close() error {
	return p.conn.Close()
}
