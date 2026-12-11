package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/test/bufconn"

	"github.com/scclabs/nodeferry/internal/backoff"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是 agent 侧的测试脚手架：一个挂在 bufconn 上的**假 hub**（实现 wire.NodeAgentServer），
// 真实证书 + 真实 gRPC 双端。范式与 internal/contract/channel_contract_test.go 的
// hubStub / newStreamFixture 一致（那里是 hub 侧，这里是 agent 侧）。
//
// 为什么值得写这么一层：agent 的关键路径——准入被拒、首次入网、already_enrolled、心跳、
// 动作流断开重连——全都发生在"与 hub 的交互"上；没有假 hub，这些路径一条都只能在真机上试。

const (
	testHubAddr  = "127.0.0.1:27443"
	testMachine  = "0123456789abcdef0123456789abcdef"
	testLeafYear = 365 * 24 * time.Hour
)

// testEnv 是"一个假 hub + 本次测试的节点根目录"。
type testEnv struct {
	hub      *fakeHub
	root     string
	defaults func() Options
}

// newTestEnv 起一个假 hub，并返回构造 agent Options 的工厂。
func newTestEnv(t *testing.T, actions map[contract.Action]ActionFunc) *testEnv {
	t.Helper()
	root := t.TempDir() // 为什么用临时目录而不是改 $HOME：$HOME 是进程级全局状态，并行用例会互相看不见
	hub := newFakeHub(t)
	env := &testEnv{hub: hub, root: root}
	env.defaults = func() Options {
		cfg := rolecfg.Agent{
			Hub: testHubAddr,
			TrustAnchor: rolecfg.TrustAnchor{
				CACert: filepath.Join(root, "pki", "hub-ca.crt"),
			},
			TokenFile: filepath.Join(root, "enroll.yaml"),
			StateDir:  filepath.Join(root, "state"),
			PKI: rolecfg.AgentPKI{
				Cert: filepath.Join(root, "pki", "agent.crt"),
				Key:  filepath.Join(root, "pki", "agent.key"),
			},
			// 绝大多数用例不关心心跳，取允许的最大值（5min）以免噪声；心跳用例单独改小。
			Heartbeat: rolecfg.Duration(rolecfg.MaxHeartbeat),
		}
		return Options{
			Config:    cfg,
			MachineID: testMachine,
			StateDir:  cfg.StateDir,
			Actions:   actions,
			// 退避取到毫秒级：用例要测的是"会不会重连"，不是"等了多久"。
			Backoff: backoff.Config{Base: time.Millisecond, Max: 5 * time.Millisecond, Factor: 2, Jitter: 0},
			Dial:    hub.dial,
		}
	}
	return env
}

// trustHubCA 把假 hub 的 CA 写到 agent 的信任锚路径（已入网模式）。
func (e *testEnv) trustHubCA(t *testing.T) {
	t.Helper()
	e.writeTrustAnchorFile(t, e.hub.ca.CertPEM)
}

// writeTrustAnchorFile 把指定的 CA 内容写到 agent 的信任锚路径。
// 用例靠它构造"信任锚与 hub 实际 CA 不一致"的场景。
func (e *testEnv) writeTrustAnchorFile(t *testing.T, caPEM []byte) {
	t.Helper()
	dir := filepath.Join(e.root, "pki")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("failed to create directory %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hub-ca.crt"), caPEM, 0o644); err != nil {
		t.Fatalf("failed to write trust anchor: %v", err)
	}
}

// writeEnrolledCert 把一张"已经能用"的客户端证书落盘（模拟已入网的节点）。
//
// elapsed 是这张证书已经用掉的有效期比例：0 表示刚好签发，0.95 表示已用 95%
// （用于测契约 §2.3 的 70% 续期触发）。
func (e *testEnv) writeEnrolledCert(t *testing.T, elapsed float64) *x509.Certificate {
	t.Helper()
	certPEM, keyPEM := makeLeaf(t, e.hub.ca, testMachine, elapsed)
	pki := filepath.Join(e.root, "pki")
	if err := identity.SaveCertKey(filepath.Join(pki, "agent.crt"), filepath.Join(pki, "agent.key"), certPEM, keyPEM); err != nil {
		t.Fatalf("failed to write client certificate: %v", err)
	}
	cert, err := identity.ParseCertPEM(certPEM)
	if err != nil {
		t.Fatalf("failed to parse test certificate: %v", err)
	}
	return cert
}

// writeTokenFile 写一份 token 文件（首次入网用）。
// fingerprint 非空时额外写 caFingerprint（用于测"指纹与 hub 实际 CA 不符时必须失败"）。
func (e *testEnv) writeTokenFile(t *testing.T, caPEM []byte, fingerprint, hub string) string {
	t.Helper()
	if hub == "" {
		hub = testHubAddr
	}
	body := "hub: " + hub + "\n" +
		"token: 00112233445566778899aabbccddeeff.ffeeddccbbaa99887766554433221100\n" +
		"caCert: |\n"
	for _, line := range pemLines(caPEM) {
		body += "  " + line + "\n"
	}
	if fingerprint != "" {
		body += "caFingerprint: " + fingerprint + "\n"
	}
	path := filepath.Join(e.root, "enroll.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("failed to write token file: %v", err)
	}
	return path
}

// pemLines 把 PEM 拆成行（YAML 块标每一行都要单独缩进）。
func pemLines(caPEM []byte) []string {
	text := string(caPEM)
	var out []string
	start := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			out = append(out, text[start:i])
			start = i + 1
		}
	}
	if start < len(text) {
		out = append(out, text[start:])
	}
	return out
}

// startAgent 构造并启动 agent，返回"Run 的退出原因"通道。
func startAgent(t *testing.T, opts Options) (*Agent, context.CancelFunc, <-chan error) {
	t.Helper()
	ag, err := New(opts)
	if err != nil {
		t.Fatalf("failed to construct agent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()
	t.Cleanup(cancel)
	return ag, cancel, done
}

// waitRun 等 Run 返回（带超时，避免用例挂死）。
func waitRun(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("agent.Run did not return within 10s")
		return nil
	}
}

// ---- 假 hub ----

// fakeHub 是挂在 bufconn 上的 wire.NodeAgentServer。
type fakeHub struct {
	// 嵌入未实现的服务端：这样以后给 proto 加 RPC 时，这个假 hub 仍然满足接口
	// （新方法一律走到 Unimplemented，而不是编译失败），用例可以只挑自己关心的路径。
	wire.UnimplementedNodeAgentServer

	ca  *identity.CA
	lis *bufconn.Listener
	srv *grpc.Server

	mu         sync.Mutex
	hellos     int
	heartbeats int
	enrolls    int
	renews     int
	reports    int
	states     []*wire.ActionState
	machineIDs []string
	// helloVerifiedIDs 记录**证书链校验通过**的 Hello 身份（VerifiedChains 非空）。
	// "会话跑在 mTLS 上"这件事必须这样断言：只看 PeerCertificates 会把一张自签证书也算进去。
	helloVerifiedIDs []string
	// enrollPeerCerts 记录 Enroll 时对端出示了几张证书（入网首跳必须是 0）。
	enrollPeerCerts []int
	// events 按发生顺序记录 Enroll / Hello：用来断言"先入网、后 mTLS 会话"这个次序。
	events []string
	// sessionOrder 按发生顺序记录每个会话的 hello / report / stream（仅用于断言补报时机）。
	sessionOrder []string
	acceptHello  bool
	alreadyEnrol bool
	// alreadyForeignCA 让 already_enrolled 的响应带一套**别的** CA：
	// 用于测"回放也不能照单全收"（见 agent_test.go 的两条用例）。
	alreadyForeignCA bool
	stream           *streamConn

	// 事件信号：带缓冲的"发生了一次"，供用例按事件等待（不用固定 sleep）。
	streamEstablished chan struct{}
	actions           chan *wire.Envelope
	receipts          chan *wire.Envelope
	// identitySignal 每收到一次身份重新声明就发一个信号：用例据此等待，不靠固定 sleep。
	identitySignal chan struct{}
	// identities 按顺序记下收到的身份重新声明（已由 hub 侧校验过的形态）。
	identities []*wire.IdentityReport
}

// ReportIdentity 收下 agent 中途重新声明的身份（契约 §3.2 的补充）。
//
// 这里只记账、不回绝（真实 hub 会按采集时刻单调合并，那由 internal/hub 的用例覆盖）：
// agent 侧要盯住的是"什么时候会声明、声明里带没带采集时刻"。
func (h *fakeHub) ReportIdentity(_ context.Context, req *wire.IdentityReport) (*wire.IdentityReportResponse, error) {
	h.mu.Lock()
	h.identities = append(h.identities, req)
	h.mu.Unlock()
	select {
	case h.identitySignal <- struct{}{}:
	default:
	}
	return &wire.IdentityReportResponse{Accepted: true}, nil
}

// streamConn 把一条 gRPC 服务端流变成"测试可以直接推帧/收帧"的通道。
type streamConn struct {
	sendToAgent chan *wire.Envelope
	fail        chan struct{}
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	ca, err := identity.NewCA("nodeferry-test-hub-ca")
	if err != nil {
		t.Fatalf("failed to generate test CA: %v", err)
	}
	serverCertPEM, serverKeyPEM, err := ca.IssueServer([]string{"127.0.0.1"}, testLeafYear)
	if err != nil {
		t.Fatalf("failed to issue test server certificate: %v", err)
	}
	serverCert, err := tls.X509KeyPair(serverCertPEM, serverKeyPEM)
	if err != nil {
		t.Fatalf("failed to load test server certificate: %v", err)
	}

	h := &fakeHub{
		ca:                ca,
		acceptHello:       true,
		streamEstablished: make(chan struct{}, 64),
		actions:           make(chan *wire.Envelope, 64),
		receipts:          make(chan *wire.Envelope, 64),
		identitySignal:    make(chan struct{}, 64),
	}
	h.lis = bufconn.Listen(1 << 20)
	// VerifyClientCertIfGiven：契约 §2.2 的 hub 侧形态——入网首跳**不带**客户端证书（允许），
	// 一旦带了就必须能验到本 CA 的链上。用 RequireAnyClientCert 会让"带了张谁都签得出来的
	// 自签证书"也通过，那样这个假 hub 就再也替我们盯不住"入网首跳到底带没带身份"这件事。
	clientPool := x509.NewCertPool()
	if !clientPool.AppendCertsFromPEM(ca.CertPEM) {
		t.Fatal("fake hub CA certificate could not be added to the client certificate pool")
	}
	h.srv = grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		MinVersion:   tls.VersionTLS13,
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    clientPool,
	})))
	wire.RegisterNodeAgentServer(h.srv, h)
	go func() { _ = h.srv.Serve(h.lis) }()
	t.Cleanup(h.srv.Stop)
	return h
}

// dial 是注入给 agent 的拨号函数：绕开 TCP，但走真实 TLS 握手与真实 gRPC。
//
// 它刻意用 InsecureSkipVerify + 信任锚指纹比对，而不是复用 Dial：Dial 的信任锚/指纹
// 逻辑本身有独立用例（dial_test.go），这里只负责把连接搭起来。
//
// 指纹比的是**信任锚自己**的公钥（与 dialConfig.Fingerprint 的定义一致，见 dial.go 的说明）：
// 拿服务端叶子证书去算会得到另一个数，那样每次连接都会被自己拒掉。
func (h *fakeHub) dial(ctx context.Context, cfg dialConfig) (Pipe, error) {
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true,
		ServerName:         "127.0.0.1",
	}
	switch {
	case cfg.ClientCert == "" && cfg.ClientKey == "":
		// 入网首跳：**不带客户端证书**（契约 §2.2）。这里刻意什么都不设置，
		// 与真实 Dial 的行为一致——带不带身份是这条用例要观测的东西之一。
	default:
		cert, err := tls.LoadX509KeyPair(cfg.ClientCert, cfg.ClientKey)
		if err != nil {
			return nil, err
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	if cfg.Fingerprint != "" {
		anchorCert, err := identity.ParseCertPEM(cfg.CACertPEM)
		if err != nil {
			return nil, fmt.Errorf("fake hub failed to parse trust anchor: %w", err)
		}
		got, err := identity.Fingerprint(identity.EncodeCertPEM(anchorCert.Raw))
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(got, cfg.Fingerprint) {
			return nil, fmt.Errorf("trust anchor fingerprint mismatch: %s != %s", got, cfg.Fingerprint)
		}
	}
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return h.lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	if err != nil {
		return nil, err
	}
	if err := waitReady(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return newConnPipe(conn), nil
}

func (h *fakeHub) Hello(ctx context.Context, req *wire.HelloRequest) (*wire.HelloResponse, error) {
	h.mu.Lock()
	h.hellos++
	h.machineIDs = append(h.machineIDs, req.GetMachineId())
	h.helloVerifiedIDs = append(h.helloVerifiedIDs, verifiedMachineID(ctx))
	h.events = append(h.events, "hello")
	h.sessionOrder = append(h.sessionOrder, "hello")
	accept := h.acceptHello
	h.mu.Unlock()
	if !accept {
		return &wire.HelloResponse{
			Accepted:                  false,
			Reason:                    "machine-id is not on the pre-registered list",
			MinSupportedBinaryVersion: "9.9.9",
			HubBinaryVersion:          "9.9.9",
		}, nil
	}
	return &wire.HelloResponse{
		Accepted:                  true,
		HubBinaryVersion:          "9.9.9",
		HubProtocolMajor:          1,
		HubProtocolMinor:          0,
		MinSupportedBinaryVersion: "0.0.1",
	}, nil
}

func (h *fakeHub) Heartbeat(context.Context, *wire.HeartbeatRequest) (*wire.HeartbeatResponse, error) {
	h.mu.Lock()
	h.heartbeats++
	h.mu.Unlock()
	return &wire.HeartbeatResponse{HubBinaryVersion: "9.9.9"}, nil
}

func (h *fakeHub) Enroll(ctx context.Context, req *wire.EnrollRequest) (*wire.EnrollResponse, error) {
	h.mu.Lock()
	h.enrolls++
	h.enrollPeerCerts = append(h.enrollPeerCerts, peerCertCount(ctx))
	h.events = append(h.events, "enroll")
	already := h.alreadyEnrol
	foreign := h.alreadyForeignCA
	h.mu.Unlock()

	certPEM, caPEM, err := h.issue(req.GetCsrPem())
	if err != nil {
		return nil, err
	}
	leaf, err := identity.ParseCertPEM(certPEM)
	if err != nil {
		return nil, err
	}
	if already && foreign {
		// 回放一张**另一套 CA** 签的证书：agent 若照单全收，就会把这套 CA 悄悄写进信任锚。
		other, err := identity.NewCA("nodeferry-other-ca")
		if err != nil {
			return nil, err
		}
		certPEM, caPEM, err = h.issueWith(other, req.GetCsrPem())
		if err != nil {
			return nil, err
		}
	}
	return &wire.EnrollResponse{
		ClientCertPem:    certPEM,
		CaCertPem:        caPEM,
		CertNotAfterUnix: leaf.NotAfter.Unix(),
		AlreadyEnrolled:  already,
	}, nil
}

func (h *fakeHub) Renew(_ context.Context, req *wire.RenewRequest) (*wire.RenewResponse, error) {
	h.mu.Lock()
	h.renews++
	h.mu.Unlock()
	certPEM, _, err := h.issue(req.GetCsrPem())
	if err != nil {
		return nil, err
	}
	leaf, err := identity.ParseCertPEM(certPEM)
	if err != nil {
		return nil, err
	}
	return &wire.RenewResponse{ClientCertPem: certPEM, CertNotAfterUnix: leaf.NotAfter.Unix()}, nil
}

func (h *fakeHub) ReportState(_ context.Context, req *wire.ReportStateRequest) (*wire.ReportStateResponse, error) {
	h.mu.Lock()
	h.reports++
	h.sessionOrder = append(h.sessionOrder, "report")
	h.states = append(h.states, req.GetStates()...)
	h.mu.Unlock()
	return &wire.ReportStateResponse{Accepted: true}, nil
}

func (h *fakeHub) ActionChannel(stream wire.NodeAgent_ActionChannelServer) error {
	sc := &streamConn{
		sendToAgent: make(chan *wire.Envelope, 64),
		fail:        make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	h.mu.Lock()
	h.stream = sc
	h.sessionOrder = append(h.sessionOrder, "stream")
	h.mu.Unlock()
	h.streamEstablished <- struct{}{}

	done := make(chan error, 2)
	go func() { done <- h.streamIncoming(ctx, stream) }()
	go func() { done <- h.streamOutgoing(ctx, stream, sc) }()

	var out error
	select {
	case out = <-done:
	case <-ctx.Done():
		out = ctx.Err()
	case <-sc.fail:
		// 用例要求"掐断这条流"：直接返回，客户端会看到流被中止。
		out = fmt.Errorf("test case deliberately closed the action stream")
	}
	cancel()
	h.mu.Lock()
	if h.stream == sc {
		h.stream = nil
	}
	h.mu.Unlock()
	return out
}

// streamIncoming 收 agent 上行的帧。上行只可能是回执（agent 从不主动推别的东西），
// 因此一律进 receipts；用方向而不是"看载荷猜"来区分上下行——动作帧同样带着非空 payload，
// 靠猜会把请求帧也塞进 receipts，用例就会拿请求当回执断言。
func (h *fakeHub) streamIncoming(ctx context.Context, stream wire.NodeAgent_ActionChannelServer) error {
	for {
		env, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		select {
		case h.receipts <- env:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (h *fakeHub) streamOutgoing(ctx context.Context, stream wire.NodeAgent_ActionChannelServer, sc *streamConn) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sc.fail:
			return fmt.Errorf("test case deliberately closed the action stream")
		case env := <-sc.sendToAgent:
			if err := stream.Send(env); err != nil {
				return err
			}
			// 记下"这一帧确实发出去了"，用例可以据此断言下发次序（而不是再猜）。
			select {
			case h.actions <- env:
			default:
			}
		}
	}
}

// ---- 用例驱动接口 ----

// sendAction 从 hub 侧推一个动作帧给 agent。
func (h *fakeHub) sendAction(t *testing.T, env *wire.Envelope) {
	t.Helper()
	h.mu.Lock()
	sc := h.stream
	h.mu.Unlock()
	if sc == nil {
		t.Fatalf("action stream not established yet, cannot dispatch action %s", env.GetActionId())
	}
	select {
	case sc.sendToAgent <- env:
	case <-time.After(5 * time.Second):
		t.Fatalf("failed to push action %s to agent within 5s", env.GetActionId())
	}
}

// waitReceipt 等指定 actionId 的回执（其它帧直接跳过，避免用例被无关动作搅乱）。
func (h *fakeHub) waitReceipt(t *testing.T, actionID string) *wire.Envelope {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case env := <-h.receipts:
			if env.GetActionId() == actionID {
				return env
			}
		case <-deadline:
			t.Fatalf("no receipt for actionId=%s within 10s", actionID)
			return nil
		}
	}
}

// identityReportCount 返回已经收到的身份重新声明次数（用于"只读动作不该声明"）。
func (h *fakeHub) identityReportCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.identities)
}

// waitIdentityReport 等一次身份重新声明并返回它（10s 内没有就失败）。
func (h *fakeHub) waitIdentityReport(t *testing.T) *wire.IdentityReport {
	t.Helper()
	select {
	case <-h.identitySignal:
		h.mu.Lock()
		defer h.mu.Unlock()
		if len(h.identities) == 0 {
			t.Fatal("received identity re-declaration signal, but no record in the journal")
		}
		return h.identities[len(h.identities)-1]
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not re-declare identity within 10s")
		return nil
	}
}

// waitStream 等一条动作流被建立。
func (h *fakeHub) waitStream(t *testing.T) {
	t.Helper()
	select {
	case <-h.streamEstablished:
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not establish action stream within 10s")
	}
}

// dropStream 掐断当前动作流（模拟网络中断）。
func (h *fakeHub) dropStream(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	sc := h.stream
	h.mu.Unlock()
	if sc == nil {
		t.Fatal("no action stream to cut right now")
	}
	select {
	case <-sc.fail:
	default:
		close(sc.fail)
	}
}

func (h *fakeHub) counters() (hellos, heartbeats, enrolls, renews, reports int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hellos, h.heartbeats, h.enrolls, h.renews, h.reports
}

// eventLog 返回按发生顺序记录的事件（enroll / hello）。
func (h *fakeHub) eventLog() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.events...)
}

// enrollPeerCertCounts 返回每次 Enroll 时对端出示的证书张数。
func (h *fakeHub) enrollPeerCertCounts() []int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]int(nil), h.enrollPeerCerts...)
}

// helloVerifiedIDsSnapshot 返回每次 Hello 时**链已校验通过**的身份。
func (h *fakeHub) helloVerifiedIDsSnapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.helloVerifiedIDs...)
}

// sessionOrderLog 返回按发生顺序记录的 hello / report / stream。
func (h *fakeHub) sessionOrderLog() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.sessionOrder...)
}

func (h *fakeHub) reportedStates() []*wire.ActionState {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*wire.ActionState, len(h.states))
	copy(out, h.states)
	return out
}

func (h *fakeHub) setAcceptHello(v bool) {
	h.mu.Lock()
	h.acceptHello = v
	h.mu.Unlock()
}

// setAlreadyEnrolled 让 Enroll 回 already_enrolled=true（证书仍由本 hub 的 CA 签发）。
func (h *fakeHub) setAlreadyEnrolled(v bool) {
	h.mu.Lock()
	h.alreadyEnrol = v
	h.mu.Unlock()
}

// setAlreadyEnrolledForeignCA 让 already_enrolled 的响应带上另一套 CA 的证书。
func (h *fakeHub) setAlreadyEnrolledForeignCA(v bool) {
	h.mu.Lock()
	h.alreadyEnrol = v
	h.alreadyForeignCA = v
	h.mu.Unlock()
}

// verifiedMachineID 只在**客户端证书链已被服务端校验通过**时返回 machine-id。
//
// 与 peerMachineID 的区别是这条用例的全部意义所在：入网成功后 agent 必须用 hub 签发的
// 正式证书重拨，服务端因此能验到链（VerifiedChains 非空）；而"随便带一张自签证书"验不到。
func verifiedMachineID(ctx context.Context) string {
	tlsInfo, ok := peerTLSInfo(ctx)
	if !ok || len(tlsInfo.State.VerifiedChains) == 0 {
		return ""
	}
	id, err := identity.MachineIDFromCert(tlsInfo.State.PeerCertificates[0])
	if err != nil {
		return ""
	}
	return id
}

// peerCertCount 返回对端在握手时出示了几张证书（0 = 没带客户端证书）。
func peerCertCount(ctx context.Context) int {
	tlsInfo, ok := peerTLSInfo(ctx)
	if !ok {
		return 0
	}
	return len(tlsInfo.State.PeerCertificates)
}

// peerTLSInfo 取对端的 TLS 握手信息。
func peerTLSInfo(ctx context.Context) (credentials.TLSInfo, bool) {
	p, ok := peer.FromContext(ctx)
	if !ok || p.AuthInfo == nil {
		return credentials.TLSInfo{}, false
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return credentials.TLSInfo{}, false
	}
	return tlsInfo, true
}

func (h *fakeHub) peerMachineID(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.AuthInfo == nil {
		return ""
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		return ""
	}
	id, err := identity.MachineIDFromCert(tlsInfo.State.PeerCertificates[0])
	if err != nil {
		return ""
	}
	return id
}

func (h *fakeHub) issue(csrPEM []byte) (certPEM, caPEM []byte, err error) {
	return h.issueWith(h.ca, csrPEM)
}

func (h *fakeHub) issueWith(ca *identity.CA, csrPEM []byte) (certPEM, caPEM []byte, err error) {
	cert, err := ca.IssueClientFromCSR(csrPEM, testLeafYear)
	if err != nil {
		return nil, nil, err
	}
	return cert, ca.CertPEM, nil
}

// ---- 证书工具 ----

// makeLeaf 直接签发一张"在给定时刻看起来已经用掉 elapsed 比例有效期"的客户端证书。
//
// 为什么不去等时间：NotBefore/NotAfter 是可以直接构造的，"证书用到 95% 时应当续期"
// 因此能在毫秒内验证，而不是真的等十个月。
func makeLeaf(t *testing.T, ca *identity.CA, machineID string, elapsed float64) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate test private key: %v", err)
	}
	sanURI, err := identity.SANURI(machineID)
	if err != nil {
		t.Fatalf("failed to generate SAN: %v", err)
	}
	u, err := url.Parse(sanURI)
	if err != nil {
		t.Fatalf("failed to parse SAN: %v", err)
	}
	now := time.Now()
	notBefore := now.Add(-time.Duration(elapsed * float64(testLeafYear)))
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(now.UnixNano() & 0x7fffffff),
		Subject:               pkix.Name{CommonName: machineID},
		NotBefore:             notBefore,
		NotAfter:              notBefore.Add(testLeafYear),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		URIs:                  []*url.URL{u},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, &key.PublicKey, ca.Key)
	if err != nil {
		t.Fatalf("failed to issue test client certificate: %v", err)
	}
	keyPEM, err = identity.EncodeKeyPEM(key)
	if err != nil {
		t.Fatalf("failed to encode test private key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM
}

// sendActionFrame 组装并下发动一帧：参数走真实的 contract.EncodeArgs，
// 因此用例里的动作帧与 hub 生产环境的帧是同一种东西（不是手搓的字节）。
func (h *fakeHub) sendActionFrame(t *testing.T, actionID string, action contract.Action, args any) {
	t.Helper()
	payload, err := contract.EncodeArgs(action, args)
	if err != nil {
		t.Fatalf("failed to encode arguments for action %s: %v", action, err)
	}
	h.sendAction(t, &wire.Envelope{
		ActionId: actionID,
		Action:   wireActionFor(t, action),
		Payload:  payload,
	})
}

// wireActionFor 把契约动作映射成线格式枚举。与 contract 内部那张表一一对应；
// 这里手写一份，是因为映射表本身是 contract 的内部细节，agent 侧的用例只该依赖线格式。
func wireActionFor(t *testing.T, a contract.Action) wire.Action {
	t.Helper()
	switch a {
	case contract.ActionFacts:
		return wire.Action_FACTS
	case contract.ActionPrep:
		return wire.Action_PREP
	case contract.ActionCutover:
		return wire.Action_CUTOVER
	case contract.ActionJoin:
		return wire.Action_JOIN
	case contract.ActionVerify:
		return wire.Action_VERIFY
	case contract.ActionReset:
		return wire.Action_RESET
	default:
		t.Fatalf("test case wrote an action not on the allowlist: %q", a)
		return wire.Action_UNSPECIFIED
	}
}
