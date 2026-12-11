package hub

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件锁定两条已有机制，二者都不引入墙钟限时（见 docs/acceptance/agent-runbook.md §8：
// "nodeferry **不设**自己的限时"）：
//
//   - 在途动作没有 hub 侧的时限：agent 保持流与心跳、只是不回执，派发就一直等，直到流关闭；
//   - 对端消失（半开 TCP、无 FIN）时，在途动作由 gRPC keepalive 在有界时间内收回，记未知并释放连接。
//
// 这两条是"不加超时也不会卡死、也不会误判"的依据：改动任何一处（比如给 DispatchTask 套一个
// context.WithTimeout）都会让这里的用例红。

// silentAgent 是只收不回的 agent：收到第一个动作后阻塞在 RunAction，直到流被关闭。
// 它模拟的是"节点在动作里跑得很久、hub 无从得知"的情形，而不是断连。
type silentAgent struct {
	once sync.Once
	got  chan struct{}
}

func (a *silentAgent) RunAction(ctx context.Context, _ contract.Envelope) ([]byte, error) {
	a.once.Do(func() { close(a.got) })
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestSilentAgentIsNotTimedOut 断言：流与心跳都活着、但不回执时，DispatchTask 持续阻塞（hub 不设墙钟限时）；
// 只有关流才得到 unknown（不是 failed，也不会自己超时重发）。
func TestSilentAgentIsNotTimedOut(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	silent := &silentAgent{got: make(chan struct{})}
	client := f.connectAgent(t, streamCtx, silent)

	// 心跳持续：证明连接是健康的，阻塞的原因只能是"没有回执"。
	go func() {
		tk := time.NewTicker(200 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-tk.C:
				_, _ = client.Heartbeat(streamCtx, &wire.HeartbeatRequest{MachineId: testMachineID})
			}
		}
	}()

	done := make(chan TaskResult, 1)
	go func() {
		done <- f.srv.DispatchTask(ctx, Task{
			BatchID:   "batch-liveness-silent",
			MachineID: testMachineID,
			Name:      testName,
			Action:    contract.ActionFacts,
			Args:      contract.FactsArgs{},
		})
	}()

	select {
	case <-silent.got:
	case <-time.After(5 * time.Second):
		t.Fatal("the action never reached the agent within 5s")
	}

	select {
	case r := <-done:
		t.Fatalf("DispatchTask returned while the agent was alive and silent (a timeout crept in?): state=%s reason=%q", r.State, r.Reason)
	case <-time.After(2 * time.Second):
	}

	cancelStream()
	select {
	case r := <-done:
		if r.State != contract.StateUnknown {
			t.Fatalf("closing the stream should record the action as unknown, got state=%s reason=%q", r.State, r.Reason)
		}
		if !strings.Contains(r.Reason, contract.ErrChannelClosed.Error()) {
			t.Fatalf("unknown should come from ErrChannelClosed (stream closed), reason=%q", r.Reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DispatchTask did not return within 5s after the stream was closed")
	}
}

// holeListener 把每条接入的连接包成 holeConn，测试可在任意时刻把它"黑洞化"。
type holeListener struct {
	net.Listener
	conns chan *holeConn
}

func (l *holeListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	hc := &holeConn{Conn: c, done: make(chan struct{})}
	l.conns <- hc
	return hc, nil
}

// holeConn 模拟"对端消失、且没有 FIN"：黑洞化后读阻塞（对端的数据与探活应答都收不到）、
// 写丢弃（本端的数据与探活都发不出去），直到本端关闭。
type holeConn struct {
	net.Conn
	mu   sync.Mutex
	hole bool
	done chan struct{}
	once sync.Once
}

func (c *holeConn) blackhole() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hole = true
}

func (c *holeConn) isHole() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hole
}

func (c *holeConn) Read(p []byte) (int, error) {
	if c.isHole() {
		<-c.done
		return 0, net.ErrClosed
	}
	return c.Conn.Read(p)
}

func (c *holeConn) Write(p []byte) (int, error) {
	if c.isHole() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *holeConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// TestHalfOpenPeerReleasesInFlightAction 断言：动作在途时对端半开（无 FIN、不再应答），
// hub 靠服务端 keepalive 在约数秒内收回该连接，在途动作记为 unknown，并摘掉这条动作流（释放连接）。
//
// 服务端 keepalive 缩到 1s/1s：这是 hub 唯一的收回机制，所以用它的真实路径（不是替身）验证。
// 注：DispatchTask 本身不持有窗口许可（许可在 run.go 的批次循环里取还），因此这里验的是
// 连接侧的释放（ActionChannel 返回、session 的 channel 摘除），而不是 window.slots。
func TestHalfOpenPeerReleasesInFlightAction(t *testing.T) {
	useServerTiming(t, func(tm *channelTiming) {
		tm.KeepaliveTime = time.Second
		tm.KeepaliveTimeout = time.Second
	})
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kp, certPEM := f.enrolled(t, ctx)

	srv, err := f.srv.GRPCServer()
	if err != nil {
		t.Fatalf("build agent gRPC server: %v", err)
	}
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	hl := &holeListener{Listener: tcp, conns: make(chan *holeConn, 4)}
	go func() { _ = srv.Serve(hl) }()
	t.Cleanup(func() { srv.Stop(); _ = tcp.Close() })

	cert, err := tls.X509KeyPair(certPEM, kp.keyPEM)
	if err != nil {
		t.Fatalf("pair cert and key: %v", err)
	}
	cfg := f.hubTLSConfig()
	cfg.Certificates = []tls.Certificate{cert}
	addr := tcp.Addr().String()
	conn, err := grpc.NewClient("passthrough:///"+addr,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(cfg)),
	)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client := wire.NewNodeAgentClient(conn)
	if _, err := client.Hello(ctx, helloRequest()); err != nil {
		t.Fatalf("Hello failed: %v", err)
	}
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("open action stream failed: %v", err)
	}
	silent := &silentAgent{got: make(chan struct{})}
	go func() { _ = contract.ServeActionChannel(ctx, stream, silent) }()
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel
	}, "waiting for action stream")
	serverSide := <-hl.conns

	done := make(chan TaskResult, 1)
	go func() {
		done <- f.srv.DispatchTask(ctx, Task{
			BatchID:   "batch-liveness-halfopen",
			MachineID: testMachineID,
			Name:      testName,
			Action:    contract.ActionFacts,
			Args:      contract.FactsArgs{},
		})
	}()
	select {
	case <-silent.got:
	case <-time.After(5 * time.Second):
		t.Fatal("the action never reached the agent within 5s")
	}

	// 动作在途：此刻让对端消失。
	serverSide.blackhole()
	select {
	case r := <-done:
		if r.State != contract.StateUnknown || !strings.Contains(r.Reason, contract.ErrChannelClosed.Error()) {
			t.Fatalf("a half-open peer should leave the action unknown (ErrChannelClosed), got state=%s reason=%q", r.State, r.Reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight action still waiting 5s after the peer vanished: keepalive did not release it")
	}

	// 连接侧释放：动作流已被摘掉，之后不再有可派发的通道。
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && !v.HasChannel
	}, "action stream should be detached after the half-open release")
}
