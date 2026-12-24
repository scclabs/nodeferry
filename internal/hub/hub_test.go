package hub

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件的测试都走**生产路径**：同一个 mTLS 配置、同一组准入拦截器、同一条
// ActionChannel 服务端实现，只是把监听器换成 bufconn（内存连接）。
//
// 为什么不做一个"测试专用 hub"：那样测的是另一套代码，准入门槛、版本协商、
// 流的所有权这些真正会出错的地方全都不在里面。bufconn 是 net.Listener 的实现，
// 换掉的是传输，不是逻辑。

const (
	testMachineID = "0123456789abcdef0123456789abcdef"
	testName      = "node-a"
	// 用文档地址段而不是 127.0.0.1：listen.address 在配置校验里就拒绝回环（节点永远连不到），
	// 测试现场也不该依赖一个生产上不合法的值。
	testHubIP = "192.0.2.10"
)

// fixture 是一套"能跑起来的最小 hub"。
type fixture struct {
	t   *testing.T
	srv *Server
	ca  *identity.CA
	// caPEM 是 hub CA 的 PEM（agent 首次入网时用它当信任锚）。
	caPEM []byte
	// tokensDir 是 hub 侧入网凭据目录（IssueEnrollmentToken 落在里面）。
	tokensDir string
	lis       *bufconn.Listener
	now       time.Time
	// cancelServe 与 serveDone 控制 ServeListener 的生命周期（见 newFixtureWith）。
	cancelServe context.CancelFunc
	serveDone   chan struct{}
}

// stopServe 取消服务并等 ServeListener 返回（含调度循环退出）。可重复调用。
func (f *fixture) stopServe() {
	f.cancelServe()
	<-f.serveDone
}

func newFixture(t *testing.T) *fixture { return newFixtureWith(t, nil) }

// newFixtureWith 在默认 fixture 上改几处配置再起服务。
//
// 为什么不在测试里直接改 f.srv.cfg：服务端 goroutine 会读配置（TLSConfig、就绪核对），
// 事后改它就是一个数据竞争——测试要么在 -race 下红，要么在真机上偶发。
// 配置在**构造前**定好，这条约束也就自然满足了。
func newFixtureWith(t *testing.T, mutate func(*rolecfg.Hub)) *fixture {
	t.Helper()
	dir := t.TempDir()
	ca, err := identity.NewCA("nodeferry-test-ca")
	if err != nil {
		t.Fatalf("failed to create CA: %v", err)
	}
	caCertPath := filepath.Join(dir, "ca.crt")
	caKeyPath := filepath.Join(dir, "ca.key")
	if err := ca.SaveNew(caCertPath, caKeyPath); err != nil {
		t.Fatalf("failed to write CA: %v", err)
	}
	caPEM, err := os.ReadFile(caCertPath)
	if err != nil {
		t.Fatalf("failed to read CA cert: %v", err)
	}
	serverCert, serverKey, err := ca.IssueServer([]string{testHubIP}, 24*time.Hour)
	if err != nil {
		t.Fatalf("failed to issue server cert: %v", err)
	}
	serverCertPath := filepath.Join(dir, "server.crt")
	serverKeyPath := filepath.Join(dir, "server.key")
	if err := identity.SaveCertKey(serverCertPath, serverKeyPath, serverCert, serverKey); err != nil {
		t.Fatalf("failed to write server cert: %v", err)
	}

	// 以 DefaultHub 为底再改：护栏（并发/冷却）与落点（kubeconfig/socket）都有默认值，
	// 手写一份字面量等于在测试里重造一遍默认值——两处一旦分叉，测试测的就不是生产路径。
	cfg, err := rolecfg.DefaultHub()
	if err != nil {
		t.Fatalf("failed to get hub default config: %v", err)
	}
	cfg.Listen = rolecfg.Listen{Address: testHubIP, Port: rolecfg.DefaultPort}
	cfg.PKI = rolecfg.HubPKI{
		CACert:     caCertPath,
		CAKey:      caKeyPath,
		ServerCert: serverCertPath,
		ServerKey:  serverKeyPath,
	}
	cfg.Identity = rolecfg.Identity{
		Enrolled: []rolecfg.Node{{MachineID: testMachineID, Name: testName}},
	}
	cfg.Clusters = []registry.Cluster{
		{Name: "cluster-a", ControlPlanes: []string{"192.0.2.1"}, CAFingerprint: strings.Repeat("a", 64)},
		{Name: "cluster-b", ControlPlanes: []string{"192.0.2.2"}, CAFingerprint: strings.Repeat("b", 64)},
	}
	cfg.Socket = filepath.Join(dir, "hub.sock")
	if mutate != nil {
		mutate(&cfg)
	}
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	srv, err := New(Options{
		Config:       cfg,
		Now:          func() time.Time { return now },
		TokensDir:    filepath.Join(dir, "enroll-tokens"),
		OfflineAfter: 3 * rolecfg.DefaultHeartbeat,
	})
	if err != nil {
		t.Fatalf("failed to build hub: %v", err)
	}
	f := &fixture{t: t, srv: srv, ca: ca, caPEM: caPEM, tokensDir: filepath.Join(dir, "enroll-tokens"), now: now}
	// 单测没有真集群 API：目标版本接缝给一个确定的、与夹具节点版本匹配的值。
	// 需要测"读不到目标版本"的用例可以覆盖它。
	f.srv.targetVersion = func(string) (string, error) { return "v1.36.4", nil }
	f.srv.ciliumCheck = func(context.Context, string, string) []string { return nil }
	f.lis = bufconn.Listen(1 << 20)
	// 服务（含调度循环）必须在测试结束前完全退出：否则循环会继续写 t.TempDir() 里的决策日志，
	// 清理目录时报 "directory not empty"（偶发）。本 Cleanup 注册在 TempDir 之后，按后进先出先于目录清理执行。
	serveCtx, cancel := context.WithCancel(context.Background())
	f.cancelServe = cancel
	f.serveDone = make(chan struct{})
	go func() { defer close(f.serveDone); _ = srv.ServeListener(serveCtx, f.lis) }()
	t.Cleanup(func() {
		f.stopServe()
		_ = f.lis.Close()
	})
	return f
}

// hubTLSConfig 给 agent 侧一份"只信这套 CA、且把对端钉死"的 TLS 配置。
func (f *fixture) hubTLSConfig() *tls.Config {
	f.t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(f.caPEM) {
		f.t.Fatal("CA cert parse failed")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ServerName: testHubIP}
}

// dialNoCert 拨入时**不带客户端证书**——首次入网的那一跳（契约 §2.2 第 2 条）。
func (f *fixture) dialNoCert(ctx context.Context) (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return f.lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(f.hubTLSConfig())),
	)
}

// dialWithCert 用已入网的身份拨入（steady-state mTLS）。
func (f *fixture) dialWithCert(ctx context.Context, certPEM []byte, key *keyPair) (*grpc.ClientConn, error) {
	f.t.Helper()
	cert, err := tls.X509KeyPair(certPEM, key.keyPEM)
	if err != nil {
		f.t.Fatalf("failed to pair cert and key: %v", err)
	}
	cfg := f.hubTLSConfig()
	cfg.Certificates = []tls.Certificate{cert}
	return grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return f.lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(cfg)),
	)
}

// keyPair 是 agent 侧的一次密钥对 + CSR。
type keyPair struct {
	keyPEM  []byte
	csrPEM  []byte
	pubKey  any
	machine string
}

// newKeyPair 生成一份"agent 自己生成私钥并自签 CSR"的材料。
func (f *fixture) newKeyPair(t *testing.T, machineID string) *keyPair {
	t.Helper()
	sanURI, err := identity.SANURI(machineID)
	if err != nil {
		t.Fatalf("failed to build identity URI: %v", err)
	}
	u, err := url.Parse(sanURI)
	if err != nil {
		t.Fatalf("failed to parse identity URI: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	keyPEM, err := identity.EncodeKeyPEM(key)
	if err != nil {
		t.Fatalf("failed to encode key: %v", err)
	}
	// 与 agent 侧同一形状：自签 CSR，SAN 是身份 URI（agent/enroll.go 的 newCertificateRequest）。
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: machineID},
		URIs:    []*url.URL{u},
	}, key)
	if err != nil {
		t.Fatalf("failed to generate CSR: %v", err)
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	return &keyPair{keyPEM: keyPEM, csrPEM: csrPEM, pubKey: key.Public(), machine: machineID}
}

// helloRequest 拼一次 Hello 请求（当前协议 + 当前二进制版本）。
func helloRequest() *wire.HelloRequest {
	proto := version.CurrentProtocol()
	return &wire.HelloRequest{
		ProtocolMajor: uint32(proto.Major),
		ProtocolMinor: uint32(proto.Minor),
		BinaryVersion: version.Version,
		MachineId:     testMachineID,
	}
}

// 下面几个测试共用一条"入网 → 带证书连上"的路径。

func TestEnrollSignsCertificateAndExplainsReplay(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	if _, _, err := f.srv.IssueEnrollmentToken(testMachineID, false); err != nil {
		t.Fatalf("failed to issue enrollment credential: %v", err)
	}
	tok, err := identity.LoadTokenFile(filepath.Join(f.tokensDir, testMachineID+".yaml"))
	if err != nil {
		t.Fatalf("failed to read enrollment credential: %v", err)
	}

	kp := f.newKeyPair(t, testMachineID)
	first := f.enroll(t, ctx, tok, kp)
	if first.GetAlreadyEnrolled() {
		t.Fatal("first enrollment must not report already_enrolled=true")
	}
	if first.GetCertNotAfterUnix() <= f.now.Unix() {
		t.Fatalf("cert expiry %d is not in the future", first.GetCertNotAfterUnix())
	}
	leaf, err := identity.ParseCertPEM(first.GetClientCertPem())
	if err != nil {
		t.Fatalf("failed to parse cert in receipt: %v", err)
	}
	if got, err := identity.MachineIDFromCert(leaf); err != nil || got != testMachineID {
		t.Fatalf("cert identity = %q (%v), want %s", got, err, testMachineID)
	}

	// 重放：同一把密钥、同一个 CSR 语义 → 回报**同一张**证书（契约 §2.2 第 4 条）。
	again := f.enroll(t, ctx, tok, &keyPair{keyPEM: kp.keyPEM, csrPEM: kp.csrPEM, pubKey: kp.pubKey, machine: testMachineID})
	if !again.GetAlreadyEnrolled() {
		t.Fatal("replay should report already_enrolled=true (the agent then switches to Renew)")
	}
	if string(again.GetClientCertPem()) != string(first.GetClientCertPem()) {
		t.Fatal("replay should return the same cert, not issue a new one")
	}

	// 换了密钥再来：重装/丢私钥的恢复路径——仍然签发新证书，但告诉它"这台已有身份"。
	kp2 := f.newKeyPair(t, testMachineID)
	renewed := f.enroll(t, ctx, tok, kp2)
	if !renewed.GetAlreadyEnrolled() {
		t.Fatal("same machine re-enrolling with a new key should report already_enrolled=true")
	}
	if string(renewed.GetClientCertPem()) == string(first.GetClientCertPem()) {
		t.Fatal("a new key must not get the old cert (the old public key does not match, TLS handshake would fail)")
	}
}

// enroll 用一份凭据入网一次。
func (f *fixture) enroll(t *testing.T, ctx context.Context, tok identity.TokenFile, kp *keyPair) *wire.EnrollResponse {
	t.Helper()
	conn, err := f.dialNoCert(ctx)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	resp, err := wire.NewNodeAgentClient(conn).Enroll(ctx, &wire.EnrollRequest{
		MachineId: testMachineID,
		Token:     tok.Token,
		CsrPem:    kp.csrPEM,
	})
	if err != nil {
		t.Fatalf("Enroll failed: %v", err)
	}
	return resp
}

func TestEnrollRejections(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// 没有凭据：这台机器没人给它发过 token。
	kp := f.newKeyPair(t, testMachineID)
	conn, err := f.dialNoCert(ctx)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	_, err = wire.NewNodeAgentClient(conn).Enroll(ctx, &wire.EnrollRequest{
		MachineId: testMachineID, Token: "abcd.efgh", CsrPem: kp.csrPEM,
	})
	if code := status.Code(err); code != codes.Unauthenticated {
		t.Fatalf("Enroll code without credentials = %v, want Unauthenticated (%v)", code, err)
	}

	// 换一枚不属于这台机器的 token：先给另一台签（那台得在名单里）。
	if _, _, err := f.srv.IssueEnrollmentToken(testMachineID, false); err != nil {
		t.Fatalf("failed to issue credential: %v", err)
	}
	// CSR 里的身份与请求声称的不一致 → 拒绝（否则一张为 A 发的 token 能给 B 签证书）。
	other := f.newKeyPair(t, "ffffffffffffffffffffffffffffffff")
	_, err = wire.NewNodeAgentClient(conn).Enroll(ctx, &wire.EnrollRequest{
		MachineId: testMachineID,
		Token:     mustToken(t, f.tokensDir, testMachineID),
		CsrPem:    other.csrPEM,
	})
	if code := status.Code(err); code != codes.PermissionDenied {
		t.Fatalf("code when CSR identity mismatches = %v, want PermissionDenied (%v)", code, err)
	}
}

func TestNonEnrollRPCWithoutCertificateIsRejected(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	conn, err := f.dialNoCert(ctx)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	// 入网首跳的连接上除了 Enroll 什么都不该能用（契约 §2.2 第 2 条）。
	_, err = wire.NewNodeAgentClient(conn).Hello(ctx, helloRequest())
	if code := status.Code(err); code != codes.Unauthenticated {
		t.Fatalf("Hello code without a cert = %v, want Unauthenticated (%v)", code, err)
	}
	// Enroll 本身**没有**被准入拦下：这条请求走到了凭据校验（错误文本是"没有待用的入网凭据"，
	// 而不是"这条连接没有可校验的客户端身份"）。成功路径由 TestEnrollSignsCertificate 覆盖。
	_, err = wire.NewNodeAgentClient(conn).Enroll(ctx, &wire.EnrollRequest{MachineId: testMachineID, Token: "x.y", CsrPem: []byte("nope")})
	if err == nil || !strings.Contains(err.Error(), "enrollment credential") {
		t.Fatalf("Enroll should reach credential validation and fail for missing credentials, got: %v", err)
	}
}

func TestHelloRejectsUnknownMachineAndVersionMismatch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	kp := f.newKeyPair(t, testMachineID)
	if _, _, err := f.srv.IssueEnrollmentToken(testMachineID, false); err != nil {
		t.Fatalf("failed to issue credential: %v", err)
	}
	certPEM := f.enroll(t, ctx, mustTokenFile(t, f.tokensDir, testMachineID), kp).GetClientCertPem()

	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("dial with cert failed: %v", err)
	}
	defer conn.Close()
	client := wire.NewNodeAgentClient(conn)

	// 谎报 machine-id：证书才是身份。
	bad := helloRequest()
	bad.MachineId = "ffffffffffffffffffffffffffffffff"
	if _, err := client.Hello(ctx, bad); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("code for a lying machine-id = %v, want PermissionDenied", status.Code(err))
	}

	// 版本过高：拒绝，并给出原因（不是连接错误）。
	high := helloRequest()
	high.BinaryVersion = "9.9.9"
	resp, err := client.Hello(ctx, high)
	if err != nil {
		t.Fatalf("Hello must not fail with a connection error: %v", err)
	}
	if resp.GetAccepted() {
		t.Fatal("a version above the hub must not be accepted")
	}
	if resp.GetMinSupportedBinaryVersion() == "" || resp.GetReason() == "" {
		t.Fatalf("rejection must report the minimum supported version and the reason: %+v", resp)
	}

	// 协议 major 不一致：同样拒绝。
	proto := helloRequest()
	proto.ProtocolMajor = uint32(version.CurrentProtocol().Major) + 1
	resp, err = client.Hello(ctx, proto)
	if err != nil {
		t.Fatalf("Hello must not fail with a connection error: %v", err)
	}
	if resp.GetAccepted() {
		t.Fatal("a protocol major mismatch must not be accepted")
	}
}

// TestHelloRejectsAgentBelowMinVersion 钉住混合版本升级现场（2026-11-15 真机遇到的那一个）：
// hub 已升到新版本、节点还是旧版本时，hub 必须**明确拒绝并回报该升到哪个版本**——
// 而不是让节点静静地连不上（在线视图里空空如也，人只能去翻日志猜）。
//
// 为什么这条以前没测：既有用例只覆盖了"agent 版本高于 hub"的那一半，而这个坑恰恰在最平常的
// 升级路径上（先升执行机、再逐台升节点）。注意 `minAgentVersion` 留空 = 跟随 hub 自身版本，
// 所以这一步不是 bug 而是必须做对的操作：hub 独占决策权，用旧判断处理新语义比连不上更危险。
func TestHelloRejectsAgentBelowMinVersion(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	kp, certPEM := f.enrolled(t, ctx)
	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	client := wire.NewNodeAgentClient(conn)

	// 把 hub 这一侧装成"刚升到 0.7.3"（测试二进制默认 0.0.0-dev，两个方向都比不出来）。
	old := version.Version
	version.Version = "0.7.3"
	t.Cleanup(func() { version.Version = old })

	// 1) minAgentVersion 留空（= 跟随 hub 自身版本）：0.7.2 的 agent 被拒，且原因是可照抄的一句。
	oldAgent := helloRequest()
	oldAgent.BinaryVersion = "0.7.2"
	resp, err := client.Hello(ctx, oldAgent)
	if err != nil {
		t.Fatalf("version mismatch is an application-level rejection, not a connection error: %v", err)
	}
	if resp.GetAccepted() {
		t.Fatal("an agent below the minimum supported version must not be accepted")
	}
	if resp.GetMinSupportedBinaryVersion() != "0.7.3" {
		t.Fatalf("must report the effective minimum supported version so operators know which version to upgrade to: %+v", resp)
	}
	if !strings.Contains(resp.GetReason(), "0.7.2") || !strings.Contains(resp.GetReason(), "0.7.3") {
		t.Fatalf("the reason must name both versions: %q", resp.GetReason())
	}
	// 被拒的 agent **不进在线视图**：status 上看不到它，这正是"节点怎么全没了"的现场。
	if _, ok := f.srv.NodeView(testMachineID); ok {
		t.Fatal("a rejected agent must not appear in the online view")
	}

	// 2) 按迁移说明临时放宽最低支持版本：同一台立刻能连上（升级期间不至于失去可见性）。
	f.srv.cfg.MinAgentVersion = "0.7.2"
	resp, err = client.Hello(ctx, oldAgent)
	if err != nil || !resp.GetAccepted() {
		t.Fatalf("after relaxing minAgentVersion the old agent should connect: %v %+v", err, resp)
	}
	if _, ok := f.srv.NodeView(testMachineID); !ok {
		t.Fatal("after relaxing it should return to the online view")
	}

	// 3) 旧 agent 不上报身份摘要 → 归属"未知"、可迁移"否"，且原因说清该去升 agent。
	view, _ := f.srv.NodeView(testMachineID)
	st := f.srv.nodeStatusOf(ctx, view, true)
	if st.GetMembership() != string(contract.MembershipUnknown) {
		t.Fatalf("membership without a reported summary should be unknown, got %q", st.GetMembership())
	}
	if st.GetMovable() != MovableNo {
		t.Fatalf("when membership is unknown it must not say movable, got %q", st.GetMovable())
	}
	if !strings.Contains(st.GetMovableReason(), "agent") {
		t.Fatalf("the reason must point to the next step (upgrade the agent), got %q", st.GetMovableReason())
	}
}

func TestActionChannelOwnershipAndOnlineView(t *testing.T) {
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

	resp, err := client.Hello(ctx, helloRequest())
	if err != nil || !resp.GetAccepted() {
		t.Fatalf("Hello failed: %v %+v", err, resp)
	}
	if _, err := client.Heartbeat(ctx, &wire.HeartbeatRequest{MachineId: testMachineID}); err != nil {
		t.Fatalf("Heartbeat failed: %v", err)
	}
	view, ok := f.srv.NodeView(testMachineID)
	if !ok || !view.Online || view.HasChannel {
		t.Fatalf("view after Hello = %+v (ok=%v), want online with no action stream yet", view, ok)
	}

	// 建立动作流，agent 侧用**生产的那条循环**（contract.ServeActionChannel）。
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("open action stream failed: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- contract.ServeActionChannel(ctx, stream, fakeHandlers{}) }()

	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel
	}, "HasChannel in the view should be true once the action stream is open")

	// 第二条流必须被拒：一条连接一个读者。
	stream2, err := client.ActionChannel(ctx)
	if err == nil {
		_, err = stream2.Recv()
	}
	if code := status.Code(err); code != codes.AlreadyExists {
		t.Fatalf("code for a second action stream = %v, want AlreadyExists (%v)", code, err)
	}

	// 进度补报会被记进视图。
	states, err := contract.EncodeStates([]contract.ActionState{
		contract.NewActionState("b-1/"+testMachineID+"/facts", contract.ActionFacts, f.now),
	})
	if err != nil {
		t.Fatalf("failed to encode progress: %v", err)
	}
	if _, err := client.ReportState(ctx, &wire.ReportStateRequest{MachineId: testMachineID, States: states}); err != nil {
		t.Fatalf("ReportState failed: %v", err)
	}
	view, _ = f.srv.NodeView(testMachineID)
	if len(view.States) != 1 {
		t.Fatalf("progress in view = %+v, want 1 entry", view.States)
	}

	// 派发一个动作：走的是同一套 GRPCChannel + ServeActionChannel。
	res := f.srv.DispatchTask(ctx, Task{
		BatchID: "b-1", MachineID: testMachineID, Name: testName, Action: contract.ActionFacts,
		Args: contract.FactsArgs{},
	})
	if !res.Ok() {
		t.Fatalf("dispatching facts failed: %+v", res)
	}
	if _, ok := res.Value.(nodefacts.Facts); !ok {
		t.Fatalf("facts result type = %T", res.Value)
	}
	cancel()
}

func TestSubmitReadinessAndBatchRun(t *testing.T) {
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
	if _, err := client.Hello(ctx, helloRequest()); err != nil {
		t.Fatalf("Hello failed: %v", err)
	}
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("open action stream failed: %v", err)
	}
	go func() { _ = contract.ServeActionChannel(ctx, stream, fakeHandlers{}) }()
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel
	}, "waiting for action stream")

	// 未受理：清单里有一台不存在的机器 → 整批拒绝，accepted=0 且逐条给原因。
	resp, err := f.srv.Submit(ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:         []string{testName, "ffffffffffffffffffffffffffffffff"},
		Actions:       []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit must not fail with an RPC error: %v", err)
	}
	if resp.GetAccepted() != 0 || len(resp.GetSkipped()) != 1 {
		t.Fatalf("on whole-batch rejection = %+v, want accepted=0 and 1 skipped", resp)
	}
	if resp.GetBatchId() != "" {
		t.Fatal("whole-batch rejection must not produce a batch ID")
	}
	if len(f.srv.batches.list()) != 0 {
		t.Fatal("whole-batch rejection must leave nothing in the batch registry")
	}

	// 受理：单台 + facts。
	resp, err = f.srv.Submit(ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:         []string{testName},
		Actions:       []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if resp.GetAccepted() != 1 || resp.GetBatchId() == "" {
		t.Fatalf("accept result = %+v", resp)
	}
	batchID := resp.GetBatchId()

	waitFor(t, func() bool {
		b, ok := f.srv.batches.get(batchID)
		return ok && !b.isRunning()
	}, "batch should finish")

	b, _ := f.srv.batches.get(batchID)
	snap := b.snapshot()
	if snap.GetState() != "succeeded" {
		t.Fatalf("batch state = %q, want succeeded (%+v)", snap.GetState(), snap)
	}
	if len(snap.GetNodes()) != 1 || snap.GetNodes()[0].GetState() != "done" {
		t.Fatalf("node progress = %+v", snap.GetNodes())
	}
	if len(snap.GetNodes()[0].GetActions()) != 1 {
		t.Fatalf("action progress = %+v", snap.GetNodes()[0].GetActions())
	}

	// 版本不等必须被拒（move 与 hub 是同一个二进制）。
	_, err = f.srv.Submit(ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b", Nodes: []string{testName},
		ClientVersion: "0.0.1", ProtocolVersion: version.CurrentProtocol().String(),
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("code when versions differ = %v, want FailedPrecondition", status.Code(err))
	}

	// 批次 ID 撞车必须被拒：同一个 ID 重复提交会让 actionId 撞车。
	b2, err := f.srv.batches.create(BatchSpec{ID: batchID})
	if err == nil {
		t.Fatal("a duplicate batch ID must be rejected")
	}
	_ = b2
}

// 调度边界保护（契约 §3.2 第 7 条）：schedule.enabled 且当前时刻落在某个窗口边界
// 的保护期（前 protectLead 到后 deadlineWait）内时，人工批次整批拒绝——
// 批次锁要留给定时任务。scheduler 自己的提交（isSchedulerCtx）不受此限。
//
// 断言用 skip 原因区分"被保护期拦下"与"走进了后续就绪核对"（节点未入网必然被
// 就绪核对拒绝）：后者恰恰证明保护期未触发。这样不需要入网设施，三种时刻都确定性。
//
// schedule 配置经 mutate 在 New 之前注入（而不是启动后再改 f.srv.cfg）：
// ServeListener 的 goroutine 会读 cfg.Schedule，启动后写它就是数据竞争。
func TestSubmitBoundaryProtection(t *testing.T) {
	protClock := time.Date(2026, 11, 17, 11, 50, 0, 0, time.UTC) // UTC 11:50 = 北京 19:50
	f := newFixtureWith(t, func(cfg *rolecfg.Hub) {
		// 以默认 schedule 为底补全启用所需项（日历/清单/日志都落在临时目录），
		// 只改本测试关心的字段——默认 07:00–20:00、15m/15m 即测试要的窗口与保护期。
		sdir := t.TempDir()
		cal := filepath.Join(sdir, "calendar.tsv")
		list := filepath.Join(sdir, "nodes.txt")
		// 日历覆盖至须晚于 fixture 的固定时刻（2026-11-17，无需标记：周二按工作日算）；
		// 清单放一台本测试不关心的机器名（observe 模式只评估，清单内容不影响提交面）。
		os.WriteFile(cal, []byte("# 覆盖至 2026-12-31\n"), 0o600)
		os.WriteFile(list, []byte("gpu-node-1\n"), 0o600)
		s := rolecfg.DefaultSchedule()
		s.Enabled = true
		s.Mode = rolecfg.ScheduleModeObserve
		s.Calendar, s.Nodes = cal, list
		s.HoldFile = filepath.Join(sdir, "hold")
		s.DecisionLog = filepath.Join(sdir, "decisions.jsonl")
		s.WorkCluster = "cluster-a"
		s.OffCluster = "cluster-b"
		cfg.Schedule = s
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	submit := func(ctx context.Context) (*wire.SubmitResponse, error) {
		return f.srv.Submit(ctx, &wire.SubmitRequest{
			FromCluster: "cluster-a", ToCluster: "cluster-b", Nodes: []string{testName},
			Actions:       []wire.Action{wire.Action_FACTS},
			ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
		})
	}
	protSkip := func(resp *wire.SubmitResponse) bool {
		return strings.Contains(resp.GetSkipped()[0].GetReason(), "boundary protection")
	}

	// fixture 的 now 是 2026-11-17 10:00 UTC = 北京 18:00（窗口中段，不落保护期）：
	// 不被保护期拦截（走到就绪核对）。
	resp, err := submit(ctx)
	if err != nil {
		t.Fatalf("Submit must not fail with an RPC error: %v", err)
	}
	if len(resp.GetSkipped()) == 0 || protSkip(resp) {
		t.Fatalf("mid-window submission hit boundary protection: %+v", resp)
	}
	if len(f.srv.batches.list()) != 0 {
		t.Fatal("no batch may be registered by a rejected submission")
	}

	// 把时钟拨到保护期内：北京 19:50（20:00 边界前 15m 提前量）。窗口按配置时区
	// 解释，fixture 的机器在 UTC 也无妨——boundaryProtect 用的是配置时区下的本地时刻。
	// s.now 只被 Submit（同 goroutine）读，测试里替换无竞争。
	f.srv.now = func() time.Time { return protClock }
	resp, err = submit(ctx)
	if err != nil {
		t.Fatalf("protection must be a whole-batch rejection, not a RPC error: %v", err)
	}
	if resp.GetAccepted() != 0 || len(resp.GetSkipped()) != 1 || !protSkip(resp) {
		t.Fatalf("protected submission = %+v, want accepted=0 and 1 protection skip", resp)
	}
	if resp.GetBatchId() != "" {
		t.Fatal("protected submission must not produce a batch ID")
	}
	if len(f.srv.batches.list()) != 0 {
		t.Fatal("protected submission must leave nothing in the batch registry")
	}

	// 调度器自己的提交：同一个保护期时刻，不受拦截（否则定时任务自我封锁）。
	resp, err = submit(withScheduler(ctx))
	if err != nil {
		t.Fatalf("scheduler Submit must not fail with an RPC error: %v", err)
	}
	if len(resp.GetSkipped()) == 0 || protSkip(resp) {
		t.Fatalf("scheduler submission inside protection hit boundary protection: %+v", resp)
	}
}

func TestSubmitSocketPermissionsAndStaleDetection(t *testing.T) {
	f := newFixture(t)
	// 路径必须短：unix socket 的 sun_path 有长度上限（macOS 104 字节），
	// t.TempDir() 在 macOS 上很长，直接用会得到 "bind: invalid argument"。
	shortDir, err := os.MkdirTemp("/tmp", "nf-hub")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	sock := filepath.Join(shortDir, "hub.sock")
	f.srv.submitPath = sock

	lis, err := f.srv.ListenSubmit()
	if err != nil {
		t.Fatalf("failed to create submit surface: %v", err)
	}
	info, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("stat socket failed: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode = %o, want 600", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(sock))
	if err != nil {
		t.Fatalf("stat dir failed: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dir mode = %o, want 700", perm)
	}

	// 已有 hub 在监听：第二个 hub 必须拒绝启动，而不是抢。
	if _, err := f.srv.ListenSubmit(); err == nil {
		t.Fatal("a second listen on the same socket must be rejected (it would mean two hubs are running)")
	}
	_ = lis.Close()

	// 残留文件（没人监听）会被清掉并重建。
	f.srv.submitSrv = nil
	lis2, err := f.srv.ListenSubmit()
	if err != nil {
		t.Fatalf("should be able to re-create after removing the stale socket: %v", err)
	}
	_ = lis2.Close()
}

func TestBatchLockRefusesSecondBatch(t *testing.T) {
	f := newFixture(t)
	if !f.srv.acquireBatch() {
		t.Fatal("the first batch-lock acquisition should succeed")
	}
	defer f.srv.releaseBatch()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kp, certPEM := f.enrolled(t, ctx)
	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	client := wire.NewNodeAgentClient(conn)
	if _, err := client.Hello(ctx, helloRequest()); err != nil {
		t.Fatalf("Hello failed: %v", err)
	}
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("open action stream failed: %v", err)
	}
	go func() { _ = contract.ServeActionChannel(ctx, stream, fakeHandlers{}) }()
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel
	}, "waiting for action stream")

	resp, err := f.srv.Submit(ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b", Nodes: []string{testName},
		Actions:       []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if resp.GetAccepted() != 0 || len(resp.GetSkipped()) != 1 {
		t.Fatalf("on batch-lock contention the whole batch must be rejected: %+v", resp)
	}
	if len(f.srv.batches.list()) != 0 {
		t.Fatal("a rejected batch must not stay in the registry (otherwise status would show a running batch that never ran)")
	}
}

// fakeHandlers 是 agent 侧的动作实现：所有动作都成功，facts 返回给定的事实集。
//
// 它**只**替掉"动手"这一步：动作流、编解码、幂等键派生、失配回执计数全都走生产实现，
// 因此这些测试能真的发现"两端对不上"的问题。
//
// facts 可注入（零值 = 空事实集）：测"facts 回执里的身份会并进在线视图"时要让节点带回一份新身份。
type fakeHandlers struct{ facts nodefacts.Facts }

func (f fakeHandlers) RunAction(ctx context.Context, req contract.Envelope) ([]byte, error) {
	switch req.Action {
	case contract.ActionFacts:
		return contract.EncodeResult(req.Action, f.facts)
	default:
		return nil, errors.New("the test handler only implements facts")
	}
}

// enrolled 走完"签凭据 → 入网"，返回之后可用的密钥与证书。
func (f *fixture) enrolled(t *testing.T, ctx context.Context) (*keyPair, []byte) {
	t.Helper()
	if _, _, err := f.srv.IssueEnrollmentToken(testMachineID, false); err != nil {
		t.Fatalf("failed to issue credential: %v", err)
	}
	kp := f.newKeyPair(t, testMachineID)
	resp := f.enroll(t, ctx, mustTokenFile(t, f.tokensDir, testMachineID), kp)
	return kp, resp.GetClientCertPem()
}

func mustTokenFile(t *testing.T, dir, machineID string) identity.TokenFile {
	t.Helper()
	tf, err := identity.LoadTokenFile(filepath.Join(dir, machineID+".yaml"))
	if err != nil {
		t.Fatalf("failed to read credential: %v", err)
	}
	return tf
}

func mustToken(t *testing.T, dir, machineID string) string {
	t.Helper()
	return mustTokenFile(t, dir, machineID).Token
}

// waitFor 等一个条件成立（带超时）：异步路径（流建立、批次跑完）必须等，不能猜。
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
}

// useServerTiming 临时缩短 hub 连接层参数；必须在 newFixture 之前调用（GRPCServer 构造时读一次）。
func useServerTiming(t *testing.T, mutate func(*channelTiming)) {
	t.Helper()
	saved := serverTiming
	mutate(&serverTiming)
	t.Cleanup(func() { serverTiming = saved })
}

// assertClosedWithin 断言对端在 within 内关闭连接（EOF / 重置）；期限内读超时即没有兜底，失败。
func assertClosedWithin(t *testing.T, conn net.Conn, within time.Duration) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(within)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 512)
	for {
		if _, err := conn.Read(buf); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatalf("connection still open %s after connecting without a handshake: no handshake timeout", within)
			}
			return
		}
	}
}

// TestHandshakeTimeoutClosesSilentConnections 验证：连上却不完成握手的连接会被及时回收
// （审计 R1-M4：TLS 握手先于准入，未认证对端可无限期占着连接）。ConnectionTimeout 缩到 300ms，
// 断言 3s 内关闭。修复前本用例红。agent 通道与提交面（unix socket）都验。
func TestHandshakeTimeoutClosesSilentConnections(t *testing.T) {
	useServerTiming(t, func(tm *channelTiming) { tm.ConnectionTimeout = 300 * time.Millisecond })
	f := newFixture(t)

	agentSrv, err := f.srv.GRPCServer()
	if err != nil {
		t.Fatalf("build agent gRPC server: %v", err)
	}
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	go func() { _ = agentSrv.Serve(tcp) }()
	t.Cleanup(func() { agentSrv.Stop(); _ = tcp.Close() })
	c, err := net.Dial("tcp", tcp.Addr().String())
	if err != nil {
		t.Fatalf("dial agent channel: %v", err)
	}
	defer c.Close()
	assertClosedWithin(t, c, 3*time.Second)

	// 提交面：路径须短（sun_path 上限），同 TestSubmitSocketPermissionsAndStaleDetection。
	shortDir, err := os.MkdirTemp("/tmp", "nf-hub")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	f.srv.submitPath = filepath.Join(shortDir, "hub.sock")
	ul, err := f.srv.ListenSubmit()
	if err != nil {
		t.Fatalf("listen submit surface: %v", err)
	}
	submitSrv, err := f.srv.SubmitGRPCServer()
	if err != nil {
		t.Fatalf("build submit gRPC server: %v", err)
	}
	go func() { _ = submitSrv.Serve(ul) }()
	t.Cleanup(submitSrv.Stop)
	uc, err := net.Dial("unix", f.srv.submitPath)
	if err != nil {
		t.Fatalf("dial submit surface: %v", err)
	}
	defer uc.Close()
	assertClosedWithin(t, uc, 3*time.Second)
}

// TestKeepaliveAllowsIdleChannel 验证保活参数相容性（运行时）：合规的客户端探活不误杀空闲连接。
//
// grpc-go 把客户端 keepalive Time 夹到不小于 10s（internal.KeepaliveMinPingTime），所以这里用
// 10s 下限，空闲 11s 必然跨过一次客户端探活；服务端 MinTime 缩到 5s（仍小于 10s），其余取生产值。
// 误配（客户端 Time < 服务端 MinTime）的拒绝需要真发出多次过密探活（10s 量级），单测跑不起来，
// 由 internal/agent 的 TestClientKeepaliveRespectsServerPolicy 守住常量关系。
func TestKeepaliveAllowsIdleChannel(t *testing.T) {
	useServerTiming(t, func(tm *channelTiming) { tm.KeepaliveMinTime = 5 * time.Second })
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kp, certPEM := f.enrolled(t, ctx)

	srv, err := f.srv.GRPCServer()
	if err != nil {
		t.Fatalf("build agent gRPC server: %v", err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.Stop(); _ = lis.Close() })

	// 经 TCP 拨入（bufconn 没有半开状态可探）；客户端保活取 agent 侧的形态。
	cert, err := tls.X509KeyPair(certPEM, kp.keyPEM)
	if err != nil {
		t.Fatalf("pair cert and key: %v", err)
	}
	cfg := f.hubTLSConfig()
	cfg.Certificates = []tls.Certificate{cert}
	addr := lis.Addr().String()
	conn, err := grpc.NewClient("passthrough:///"+addr,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(cfg)),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 10 * time.Second, Timeout: 20 * time.Second, PermitWithoutStream: true}),
	)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer conn.Close()

	conn.Connect()
	if err := waitState(ctx, conn, connectivity.Ready, 5*time.Second); err != nil {
		t.Fatalf("connection not READY: %v", err)
	}
	wctx, wcancel := context.WithTimeout(ctx, 11*time.Second)
	defer wcancel()
	if conn.WaitForStateChange(wctx, connectivity.Ready) {
		t.Fatalf("idle connection left READY across a client keepalive period (now %s)", conn.GetState())
	}
	if _, err := wire.NewNodeAgentClient(conn).Heartbeat(ctx, &wire.HeartbeatRequest{MachineId: testMachineID}); err != nil {
		t.Fatalf("heartbeat after an idle keepalive period failed: %v", err)
	}
}

// waitState 等连接进入 want（有上限）。
func waitState(ctx context.Context, conn *grpc.ClientConn, want connectivity.State, d time.Duration) error {
	wctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for conn.GetState() != want {
		if !conn.WaitForStateChange(wctx, conn.GetState()) {
			return fmt.Errorf("state %s after %s, want %s", conn.GetState(), d, want)
		}
	}
	return nil
}

// expiryCert 签一张只供到期检查用的证书（只看 NotAfter 与 IsCA），返回解析结果与 PEM。
func expiryCert(t *testing.T, notAfter time.Time, isCA bool) (*x509.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "expiry-test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter, BasicConstraintsValid: true, IsCA: isCA,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// logRecord 是一条被捕获的 Warn/Error。
type logRecord struct {
	level, msg string
	kv         map[string]any
}

// levelLog 捕获 Warn/Error。delay 让每次写日志变慢，使"关停时 goroutine 仍在写"能被逮到。
type levelLog struct {
	mu    sync.Mutex
	delay time.Duration
	recs  []logRecord
}

func (l *levelLog) Debug(string, ...any) {}
func (l *levelLog) Info(string, ...any)  {}
func (l *levelLog) Warn(msg string, args ...any) {
	l.add("warn", msg, args)
}
func (l *levelLog) Error(msg string, args ...any) {
	l.add("error", msg, args)
}

func (l *levelLog) add(level, msg string, args []any) {
	time.Sleep(l.delay)
	kv := map[string]any{}
	for i := 0; i+1 < len(args); i += 2 {
		kv[fmt.Sprint(args[i])] = args[i+1]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, logRecord{level, msg, kv})
}

func (l *levelLog) snapshot() []logRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]logRecord(nil), l.recs...)
}

// expiryServer 造只够跑到期检查的 Server：CA 解析结果直接给，服务端证书写成 PEM 文件（与生产一致）。
func expiryServer(t *testing.T, caNotAfter, serverNotAfter time.Time) (*Server, *levelLog) {
	t.Helper()
	dir := t.TempDir()
	caCert, _ := expiryCert(t, caNotAfter, true)
	_, serverPEM := expiryCert(t, serverNotAfter, false)
	serverPath := filepath.Join(dir, "hub.crt")
	if err := os.WriteFile(serverPath, serverPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	lg := &levelLog{}
	srv := &Server{
		cfg: rolecfg.Hub{PKI: rolecfg.HubPKI{CACert: filepath.Join(dir, "ca.crt"), ServerCert: serverPath}},
		ca:  &identity.CA{Cert: caCert},
		log: lg,
	}
	return srv, lg
}

// runExpiryOnce 走 Run 实际调用的启动段（startExpiryWatch）并立刻按 Run 的方式收尾。
// Run 本身要绑定 listen.address，测试里是文档地址段，绑不上，所以测它调用的这一段。
func runExpiryOnce(srv *Server) {
	ctx, cancel := context.WithCancel(context.Background())
	srv.stopExpiryWatch(cancel, srv.startExpiryWatch(ctx))
}

// TestCertExpiryAtStartup 启动段的首次检查：10 天后到期的服务端证书出一条 warn（用途、到期时间、剩余天数）；
// 远未到期不出；CA 将到期与服务端已过期分别出 warn 与 error。
func TestCertExpiryAtStartup(t *testing.T) {
	day := 24 * time.Hour
	now := time.Now()
	notAfter := now.Add(10*day + 12*time.Hour)
	srv, lg := expiryServer(t, now.Add(10*365*day), notAfter)
	runExpiryOnce(srv)
	recs := lg.snapshot()
	if len(recs) != 1 || recs[0].level != "warn" || recs[0].kv["certificate"] != "server" ||
		recs[0].kv["remainingDays"] != 10 || recs[0].kv["notAfter"] != notAfter.UTC().Format(time.RFC3339) {
		t.Fatalf("want one server warn with 10 remaining days, got %+v", recs)
	}

	srv, lg = expiryServer(t, now.Add(10*365*day), now.Add(365*day))
	runExpiryOnce(srv)
	if recs := lg.snapshot(); len(recs) != 0 {
		t.Fatalf("healthy certificates must not log: %+v", recs)
	}

	srv, lg = expiryServer(t, now.Add(100*day), now.Add(-time.Hour))
	runExpiryOnce(srv)
	recs = lg.snapshot()
	if len(recs) != 2 || recs[0].level != "warn" || recs[0].kv["certificate"] != "ca" ||
		recs[1].level != "error" || recs[1].kv["certificate"] != "server" {
		t.Fatalf("want a CA warn then a server error, got %+v", recs)
	}
}

// TestExpiryWatchRechecksAndStopsBeforeReturn 验证每日重查（测试里缩短间隔）以及
// stopExpiryWatch 返回时 goroutine 已退出、之后不再写日志。
func TestExpiryWatchRechecksAndStopsBeforeReturn(t *testing.T) {
	old := expiryCheckInterval
	expiryCheckInterval = 5 * time.Millisecond
	t.Cleanup(func() { expiryCheckInterval = old })

	srv, lg := expiryServer(t, time.Now().Add(10*365*24*time.Hour), time.Now().Add(10*24*time.Hour))
	lg.delay = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := srv.startExpiryWatch(ctx)
	for deadline := time.Now().Add(5 * time.Second); len(lg.snapshot()) < 3; {
		if time.Now().After(deadline) {
			t.Fatalf("expiry was not rechecked repeatedly: %d records", len(lg.snapshot()))
		}
		time.Sleep(time.Millisecond)
	}

	srv.stopExpiryWatch(cancel, done)
	select {
	case <-done:
	default:
		t.Fatal("stopExpiryWatch returned while the recheck goroutine was still running")
	}
	after := len(lg.snapshot())
	time.Sleep(60 * time.Millisecond)
	if n := len(lg.snapshot()); n != after {
		t.Fatalf("expiry check logged after stop: %d -> %d", after, n)
	}
}

// setCertCheckInterval 把服务端证书的重查间隔压到测试值（0 = 每次握手都查），用例结束时还原。
func setCertCheckInterval(t *testing.T, d time.Duration) {
	t.Helper()
	old := certCheckInterval
	certCheckInterval = d
	t.Cleanup(func() { certCheckInterval = old })
}

// servedSerial 开一条全新的 TLS 连接（新 grpc 连接即新握手），返回服务端叶子证书的序列号。
// 握手没成功就直接失败：本函数只回答"这次握手拿到的是哪张证书"。
func (f *fixture) servedSerial(t *testing.T) *big.Int {
	t.Helper()
	cfg := f.hubTLSConfig()
	var serial *big.Int
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		serial = cs.PeerCertificates[0].SerialNumber
		return nil
	}
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return f.lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(cfg)),
	)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn.Connect()
	for st := conn.GetState(); st != connectivity.Ready; st = conn.GetState() {
		if st == connectivity.TransientFailure || !conn.WaitForStateChange(ctx, st) {
			t.Fatalf("handshake did not succeed (state %s)", st)
		}
	}
	return serial
}

// TestServerPicksUpRenewedCertWithoutRestart 续期后不重启 hub，新握手就拿到新证书。
func TestServerPicksUpRenewedCertWithoutRestart(t *testing.T) {
	f := newFixture(t)
	setCertCheckInterval(t, 0)
	pki := f.srv.cfg.PKI

	first := f.servedSerial(t)
	renewed, err := identity.RenewServerCert(identity.CAFiles{
		CACert: pki.CACert, CAKey: pki.CAKey, ServerCert: pki.ServerCert, ServerKey: pki.ServerKey,
	})
	if err != nil {
		t.Fatalf("RenewServerCert failed: %v", err)
	}
	second := f.servedSerial(t)
	if first.Cmp(renewed.SerialNumber) == 0 {
		t.Fatal("test setup: the renewed certificate must differ from the first one")
	}
	if second.Cmp(renewed.SerialNumber) != 0 {
		t.Fatalf("the next handshake must present the renewed certificate: got serial %v, want %v", second, renewed.SerialNumber)
	}
}

// TestServerKeepsServingWhenCertFilesAreMidSwap 复现"两次 rename 之间"的不配对状态：
// 握手继续用上一份可用证书并成功；文件配对恢复后，下一次握手拿到新证书。
func TestServerKeepsServingWhenCertFilesAreMidSwap(t *testing.T) {
	f := newFixture(t)
	setCertCheckInterval(t, 0)
	pki := f.srv.cfg.PKI
	files := identity.CAFiles{CACert: pki.CACert, CAKey: pki.CAKey, ServerCert: pki.ServerCert, ServerKey: pki.ServerKey}

	oldCertPEM := readFileOrFail(t, pki.ServerCert)
	oldSerial := f.servedSerial(t)

	renewed, err := identity.RenewServerCert(files)
	if err != nil {
		t.Fatalf("RenewServerCert failed: %v", err)
	}
	newCertPEM := readFileOrFail(t, pki.ServerCert)
	newKeyPEM := readFileOrFail(t, pki.ServerKey)

	// 中间态：私钥已换成新的，证书还是旧的（不配对）。
	if err := os.WriteFile(pki.ServerCert, oldCertPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pki.ServerKey, newKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.servedSerial(t); got.Cmp(oldSerial) != 0 {
		t.Fatalf("while the pair is broken the hub must keep serving the previous certificate: got serial %v, want %v", got, oldSerial)
	}

	// 配对恢复：证书换成新的（私钥已经是新的）。
	if err := os.WriteFile(pki.ServerCert, newCertPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := f.servedSerial(t); got.Cmp(renewed.SerialNumber) != 0 {
		t.Fatalf("after the pair is restored the next handshake must present the renewed certificate: got %v, want %v", got, renewed.SerialNumber)
	}
}

// certLog 记下每条日志的级别（levelLog 只收 warn/error，而这里要数的恰恰是 info）。
type certLog struct {
	mu   sync.Mutex
	recs []string
}

func (l *certLog) Debug(string, ...any) {}
func (l *certLog) Info(string, ...any)  { l.add("info") }
func (l *certLog) Warn(string, ...any)  { l.add("warn") }
func (l *certLog) Error(string, ...any) { l.add("error") }

func (l *certLog) add(level string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, level)
}

func (l *certLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.recs...)
}

// TestCertReloaderLogsOnlyOnTransitions 坏了记一次 warn，持续坏着不刷屏，恢复记一次 info。
func TestCertReloaderLogsOnlyOnTransitions(t *testing.T) {
	setCertCheckInterval(t, 0)
	dir := t.TempDir()
	files := identity.CAFiles{
		CACert: filepath.Join(dir, "ca.crt"), CAKey: filepath.Join(dir, "ca.key"),
		ServerCert: filepath.Join(dir, "server.crt"), ServerKey: filepath.Join(dir, "server.key"),
	}
	if _, err := identity.InitHubCA(files, "nodeferry-test-ca", []string{testHubIP}); err != nil {
		t.Fatalf("InitHubCA failed: %v", err)
	}
	goodKey := readFileOrFail(t, files.ServerKey)
	lg := &certLog{}
	r, err := newCertReloader(files.ServerCert, files.ServerKey, &Server{log: lg})
	if err != nil {
		t.Fatalf("newCertReloader failed: %v", err)
	}

	if err := os.WriteFile(files.ServerKey, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := r.get(nil); err != nil {
			t.Fatalf("a broken pair must not fail the handshake: %v", err)
		}
	}
	if recs := lg.snapshot(); len(recs) != 1 || recs[0] != "warn" {
		t.Fatalf("a persistently broken pair must warn exactly once, got %v", recs)
	}

	if err := os.WriteFile(files.ServerKey, goodKey, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.get(nil); err != nil {
		t.Fatal(err)
	}
	if recs := lg.snapshot(); len(recs) != 2 || recs[1] != "info" {
		t.Fatalf("recovery must be logged once as info, got %v", recs)
	}
}

func readFileOrFail(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s failed: %v", path, err)
	}
	return data
}

// TestServerTLSConfigKeepsItsSettings 钉住热加载改造时不许动的那几项：TLS 1.3、
// VerifyClientCertIfGiven（首跳不带证书）、ClientCAs 是 CA 池；证书只经 GetCertificate 给出。
func TestServerTLSConfigKeepsItsSettings(t *testing.T) {
	f := newFixture(t)
	cfg, err := f.srv.TLSConfig()
	if err != nil {
		t.Fatalf("TLSConfig failed: %v", err)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = %#x, want TLS 1.3", cfg.MinVersion)
	}
	if cfg.ClientAuth != tls.VerifyClientCertIfGiven {
		t.Fatalf("ClientAuth = %v, want VerifyClientCertIfGiven", cfg.ClientAuth)
	}
	if cfg.ClientCAs == nil || len(cfg.ClientCAs.Subjects()) == 0 {
		t.Fatal("ClientCAs must be the hub CA pool")
	}
	if cfg.GetCertificate == nil || len(cfg.Certificates) != 0 {
		t.Fatal("the server certificate must come from GetCertificate (hot reload), not a static Certificates list")
	}
}

func TestStatusMissingBatchNotFoundMessage(t *testing.T) {
	f := newFixture(t)
	_, err := f.srv.Status(context.Background(), &wire.StatusRequest{BatchId: "b-missing"})
	if err == nil {
		t.Fatal("Status for unknown batchId must return an error")
	}
	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("expected gRPC status error, got %v", err)
	}
	if st.Code() != codes.NotFound {
		t.Fatalf("status code = %v, want %v", st.Code(), codes.NotFound)
	}
	msg := st.Message()
	const tail = "ask the nodes themselves for node-side facts (the agent's local progress)"
	if !strings.Contains(msg, "no batch b-missing in hub memory") {
		t.Fatalf("message missing batch identifier: %q", msg)
	}
	if got := strings.Count(msg, tail); got != 1 {
		t.Fatalf("expected tail sentence exactly once, got %d in %q", got, msg)
	}
}
