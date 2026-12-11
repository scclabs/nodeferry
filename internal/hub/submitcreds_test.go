package hub

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/peer"

	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件锁住提交面的鉴权判定（契约 contract-submit.md §1）：对端 uid == hub 进程 uid，
// 其余一律在握手阶段拒绝——连接不建立，任何 RPC 都不会进入。
//
// 只替换"内核给的 uid"这一步（peerUIDOf），比较与拒绝路径仍走生产代码。

// closeRecorder 记录 Close 是否被调用：握手拒绝必须关连接。
type closeRecorder struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeRecorder) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// pipeConn 返回一条非 unix 的内存连接（net.Pipe），以及它的对端（留给调用方关闭）。
func pipeConn(t *testing.T) (*closeRecorder, net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	return &closeRecorder{Conn: a}, b
}

// withPeerUID 把"内核报告的对端 uid"固定成 uid，测试结束恢复生产实现。
// 必须在起服务端之前调用（服务端 goroutine 读这个变量）。
func withPeerUID(t *testing.T, uid int) {
	t.Helper()
	saved := peerUIDOf
	peerUIDOf = func(net.Conn) (int, error) { return uid, nil }
	t.Cleanup(func() { peerUIDOf = saved })
}

// serveSubmitForTest 在真实 unix socket 上起提交面，返回 socket 路径。
// 路径须短：sun_path 有长度上限（macOS 104 字节）。
func serveSubmitForTest(t *testing.T, f *fixture) string {
	t.Helper()
	shortDir, err := os.MkdirTemp("/tmp", "nf-hub")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	f.srv.submitPath = filepath.Join(shortDir, "hub.sock")
	lis, err := f.srv.ListenSubmit()
	if err != nil {
		t.Fatalf("listen submit surface: %v", err)
	}
	srv, err := f.srv.SubmitGRPCServer()
	if err != nil {
		t.Fatalf("build submit gRPC server: %v", err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return f.srv.submitPath
}

// assertHandshakeRejected 断言握手拒绝：返回错误、不交出连接与身份、连接被关闭。
func assertHandshakeRejected(t *testing.T, conn *closeRecorder) error {
	t.Helper()
	got, info, err := unixCreds{}.ServerHandshake(conn)
	if err == nil {
		t.Fatalf("handshake must be rejected, got conn=%v auth=%v", got, info)
	}
	if got != nil || info != nil {
		t.Fatal("rejected handshake must not return a connection or auth info")
	}
	if !conn.closed.Load() {
		t.Fatal("rejected connection must be closed")
	}
	return err
}

// TestSubmitHandshakeAcceptsSameUID：对端 uid == hub uid → 握手通过，身份可被审计读取。
func TestSubmitHandshakeAcceptsSameUID(t *testing.T) {
	withPeerUID(t, os.Getuid())
	conn, _ := pipeConn(t)
	got, info, err := unixCreds{}.ServerHandshake(conn)
	if err != nil {
		t.Fatalf("same-uid handshake must pass: %v", err)
	}
	if got != conn {
		t.Fatal("accepted connection must be returned unchanged")
	}
	if conn.closed.Load() {
		t.Fatal("accepted connection must not be closed")
	}
	ai, ok := info.(unixAuthInfo)
	if !ok || ai.uid != os.Getuid() || ai.AuthType() != "unix-peercred" {
		t.Fatalf("auth info = %#v, want unixAuthInfo{uid:%d}", info, os.Getuid())
	}
	// 审计留痕：经 peer.FromContext 进入 peerUnixInfo 后，uid 字段就是这个 uid。
	ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: conn.RemoteAddr(), AuthInfo: info})
	if uid, _ := peerUnixInfo(ctx); uid != strconv.Itoa(os.Getuid()) {
		t.Fatalf("audit uid = %q, want %d", uid, os.Getuid())
	}
}

// TestSubmitHandshakeRejectsOtherUID：对端 uid != hub uid → 握手拒绝，连接关闭；
// 真实 socket 上 DialSubmit（内含一次 Status 探测）因此失败——拒绝发生在任何 RPC 之前。
func TestSubmitHandshakeRejectsOtherUID(t *testing.T) {
	other := os.Getuid() + 1
	withPeerUID(t, other)
	conn, _ := pipeConn(t)
	err := assertHandshakeRejected(t, conn)
	if !strings.Contains(err.Error(), fmt.Sprintf("peer uid=%d", other)) {
		t.Fatalf("error must name the rejected peer uid %d: %v", other, err)
	}

	f := newFixture(t)
	sock := serveSubmitForTest(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if c, err := DialSubmit(ctx, sock); err == nil {
		_ = c.Close()
		t.Fatal("a different-uid caller must not reach any RPC over the submit socket")
	}
}

// TestSubmitHandshakeRejectsRootWhenHubIsNotRoot：hub 非 root 时，root 调用方（uid 0）也被拒。
func TestSubmitHandshakeRejectsRootWhenHubIsNotRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("hub runs as root: uid 0 is the hub's own uid, so there is no root-caller case to lock")
	}
	withPeerUID(t, 0)
	conn, _ := pipeConn(t)
	assertHandshakeRejected(t, conn)
}

// TestSubmitHandshakeRejectsNonUnixConn：取不到内核凭据（非 unix 连接）→ 拒绝。
// 不注入 peerUIDOf，走平台真实实现：net.Pipe 不是 *net.UnixConn，平台实现返回错误。
func TestSubmitHandshakeRejectsNonUnixConn(t *testing.T) {
	conn, _ := pipeConn(t)
	err := assertHandshakeRejected(t, conn)
	if !strings.Contains(err.Error(), "cannot be confirmed") {
		t.Fatalf("error must say the caller identity cannot be confirmed: %v", err)
	}
}

// TestSubmitSocketSameUIDReachesRPC：真实 unix socket + 真实凭据，同 uid 调用只读 Status 成功。
// 是接缝之外的正常路径回归保护（此前 hub 包内没有经 socket 的 RPC 用例）。
func TestSubmitSocketSameUIDReachesRPC(t *testing.T) {
	f := newFixture(t)
	sock := serveSubmitForTest(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := DialSubmit(ctx, sock)
	if err != nil {
		t.Fatalf("same-uid dial must succeed: %v", err)
	}
	defer conn.Close()
	resp, err := wire.NewHubSubmitClient(conn).Status(ctx, &wire.StatusRequest{})
	if err != nil {
		t.Fatalf("Status over the submit socket failed: %v", err)
	}
	if resp.GetHubVersion() != version.Version {
		t.Fatalf("hub version = %q, want %q", resp.GetHubVersion(), version.Version)
	}
}
