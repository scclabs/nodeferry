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
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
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
	testHubIP     = "127.0.0.1"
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
		t.Fatalf("建 CA 失败: %v", err)
	}
	caCertPath := filepath.Join(dir, "ca.crt")
	caKeyPath := filepath.Join(dir, "ca.key")
	if err := ca.SaveNew(caCertPath, caKeyPath); err != nil {
		t.Fatalf("落盘 CA 失败: %v", err)
	}
	caPEM, err := os.ReadFile(caCertPath)
	if err != nil {
		t.Fatalf("读 CA 证书失败: %v", err)
	}
	serverCert, serverKey, err := ca.IssueServer([]string{testHubIP}, 24*time.Hour)
	if err != nil {
		t.Fatalf("签发服务端证书失败: %v", err)
	}
	serverCertPath := filepath.Join(dir, "server.crt")
	serverKeyPath := filepath.Join(dir, "server.key")
	if err := identity.SaveCertKey(serverCertPath, serverKeyPath, serverCert, serverKey); err != nil {
		t.Fatalf("落盘服务端证书失败: %v", err)
	}

	// 以 DefaultHub 为底再改：护栏（并发/冷却）与落点（kubeconfig/socket）都有默认值，
	// 手写一份字面量等于在测试里重造一遍默认值——两处一旦分叉，测试测的就不是生产路径。
	cfg, err := rolecfg.DefaultHub()
	if err != nil {
		t.Fatalf("取 hub 默认配置失败: %v", err)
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
		t.Fatalf("构造 hub 失败: %v", err)
	}
	f := &fixture{t: t, srv: srv, ca: ca, caPEM: caPEM, tokensDir: filepath.Join(dir, "enroll-tokens"), now: now}
	f.lis = bufconn.Listen(1 << 20)
	go func() { _ = srv.ServeListener(context.Background(), f.lis) }()
	t.Cleanup(func() { _ = f.lis.Close() })
	return f
}

// hubTLSConfig 给 agent 侧一份"只信这套 CA、且把对端钉死"的 TLS 配置。
func (f *fixture) hubTLSConfig() *tls.Config {
	f.t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(f.caPEM) {
		f.t.Fatal("CA 证书解析失败")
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
		f.t.Fatalf("配对证书与私钥失败: %v", err)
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
		t.Fatalf("拼身份 URI 失败: %v", err)
	}
	u, err := url.Parse(sanURI)
	if err != nil {
		t.Fatalf("解析身份 URI 失败: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	keyPEM, err := identity.EncodeKeyPEM(key)
	if err != nil {
		t.Fatalf("编码私钥失败: %v", err)
	}
	// 与 agent 侧同一形状：自签 CSR，SAN 是身份 URI（agent/enroll.go 的 newCertificateRequest）。
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: machineID},
		URIs:    []*url.URL{u},
	}, key)
	if err != nil {
		t.Fatalf("生成 CSR 失败: %v", err)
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
		t.Fatalf("签发入网凭据失败: %v", err)
	}
	tok, err := identity.LoadTokenFile(filepath.Join(f.tokensDir, testMachineID+".yaml"))
	if err != nil {
		t.Fatalf("读入网凭据失败: %v", err)
	}

	kp := f.newKeyPair(t, testMachineID)
	first := f.enroll(t, ctx, tok, kp)
	if first.GetAlreadyEnrolled() {
		t.Fatal("首次入网不该报 already_enrolled=true")
	}
	if first.GetCertNotAfterUnix() <= f.now.Unix() {
		t.Fatalf("证书到期时间 %d 不在未来", first.GetCertNotAfterUnix())
	}
	leaf, err := identity.ParseCertPEM(first.GetClientCertPem())
	if err != nil {
		t.Fatalf("回执里的证书解析失败: %v", err)
	}
	if got, err := identity.MachineIDFromCert(leaf); err != nil || got != testMachineID {
		t.Fatalf("证书身份 = %q (%v)，期望 %s", got, err, testMachineID)
	}

	// 重放：同一把密钥、同一个 CSR 语义 → 回报**同一张**证书（契约 §2.2 第 4 条）。
	again := f.enroll(t, ctx, tok, &keyPair{keyPEM: kp.keyPEM, csrPEM: kp.csrPEM, pubKey: kp.pubKey, machine: testMachineID})
	if !again.GetAlreadyEnrolled() {
		t.Fatal("重放应当报 already_enrolled=true（agent 据此改走 Renew）")
	}
	if string(again.GetClientCertPem()) != string(first.GetClientCertPem()) {
		t.Fatal("重放应当回报同一张证书，而不是重新签发")
	}

	// 换了密钥再来：重装/丢私钥的恢复路径——仍然签发新证书，但告诉它"这台已有身份"。
	kp2 := f.newKeyPair(t, testMachineID)
	renewed := f.enroll(t, ctx, tok, kp2)
	if !renewed.GetAlreadyEnrolled() {
		t.Fatal("同一台机器换密钥重新入网应当报 already_enrolled=true")
	}
	if string(renewed.GetClientCertPem()) == string(first.GetClientCertPem()) {
		t.Fatal("换了密钥不该拿到旧证书（旧公钥与它不匹配，TLS 握手会用不了）")
	}
}

// enroll 用一份凭据入网一次。
func (f *fixture) enroll(t *testing.T, ctx context.Context, tok identity.TokenFile, kp *keyPair) *wire.EnrollResponse {
	t.Helper()
	conn, err := f.dialNoCert(ctx)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer conn.Close()
	resp, err := wire.NewNodeAgentClient(conn).Enroll(ctx, &wire.EnrollRequest{
		MachineId: testMachineID,
		Token:     tok.Token,
		CsrPem:    kp.csrPEM,
	})
	if err != nil {
		t.Fatalf("Enroll 失败: %v", err)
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
		t.Fatalf("拨号失败: %v", err)
	}
	defer conn.Close()
	_, err = wire.NewNodeAgentClient(conn).Enroll(ctx, &wire.EnrollRequest{
		MachineId: testMachineID, Token: "abcd.efgh", CsrPem: kp.csrPEM,
	})
	if code := status.Code(err); code != codes.Unauthenticated {
		t.Fatalf("没有凭据时 Enroll 的码 = %v，期望 Unauthenticated（%v）", code, err)
	}

	// 换一枚不属于这台机器的 token：先给另一台签（那台得在名单里）。
	if _, _, err := f.srv.IssueEnrollmentToken(testMachineID, false); err != nil {
		t.Fatalf("签发凭据失败: %v", err)
	}
	// CSR 里的身份与请求声称的不一致 → 拒绝（否则一张为 A 发的 token 能给 B 签证书）。
	other := f.newKeyPair(t, "ffffffffffffffffffffffffffffffff")
	_, err = wire.NewNodeAgentClient(conn).Enroll(ctx, &wire.EnrollRequest{
		MachineId: testMachineID,
		Token:     mustToken(t, f.tokensDir, testMachineID),
		CsrPem:    other.csrPEM,
	})
	if code := status.Code(err); code != codes.PermissionDenied {
		t.Fatalf("CSR 身份不一致时的码 = %v，期望 PermissionDenied（%v）", code, err)
	}
}

func TestNonEnrollRPCWithoutCertificateIsRejected(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	conn, err := f.dialNoCert(ctx)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer conn.Close()
	// 入网首跳的连接上除了 Enroll 什么都不该能用（契约 §2.2 第 2 条）。
	_, err = wire.NewNodeAgentClient(conn).Hello(ctx, helloRequest())
	if code := status.Code(err); code != codes.Unauthenticated {
		t.Fatalf("无证书调 Hello 的码 = %v，期望 Unauthenticated（%v）", code, err)
	}
	// Enroll 本身**没有**被准入拦下：这条请求走到了凭据校验（错误文本是"没有待用的入网凭据"，
	// 而不是"这条连接没有可校验的客户端身份"）。成功路径由 TestEnrollSignsCertificate 覆盖。
	_, err = wire.NewNodeAgentClient(conn).Enroll(ctx, &wire.EnrollRequest{MachineId: testMachineID, Token: "x.y", CsrPem: []byte("nope")})
	if err == nil || !strings.Contains(err.Error(), "enrollment credential") {
		t.Fatalf("Enroll 应当走到凭据校验并因缺凭据失败，实际: %v", err)
	}
}

func TestHelloRejectsUnknownMachineAndVersionMismatch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	kp := f.newKeyPair(t, testMachineID)
	if _, _, err := f.srv.IssueEnrollmentToken(testMachineID, false); err != nil {
		t.Fatalf("签发凭据失败: %v", err)
	}
	certPEM := f.enroll(t, ctx, mustTokenFile(t, f.tokensDir, testMachineID), kp).GetClientCertPem()

	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("带证书拨号失败: %v", err)
	}
	defer conn.Close()
	client := wire.NewNodeAgentClient(conn)

	// 谎报 machine-id：证书才是身份。
	bad := helloRequest()
	bad.MachineId = "ffffffffffffffffffffffffffffffff"
	if _, err := client.Hello(ctx, bad); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("谎报 machine-id 的码 = %v，期望 PermissionDenied", status.Code(err))
	}

	// 版本过高：拒绝，并给出原因（不是连接错误）。
	high := helloRequest()
	high.BinaryVersion = "9.9.9"
	resp, err := client.Hello(ctx, high)
	if err != nil {
		t.Fatalf("Hello 不该以连接错误失败: %v", err)
	}
	if resp.GetAccepted() {
		t.Fatal("版本高于 hub 时不该受理")
	}
	if resp.GetMinSupportedBinaryVersion() == "" || resp.GetReason() == "" {
		t.Fatalf("拒绝时必须回报最低支持版本与原因：%+v", resp)
	}

	// 协议 major 不一致：同样拒绝。
	proto := helloRequest()
	proto.ProtocolMajor = uint32(version.CurrentProtocol().Major) + 1
	resp, err = client.Hello(ctx, proto)
	if err != nil {
		t.Fatalf("Hello 不该以连接错误失败: %v", err)
	}
	if resp.GetAccepted() {
		t.Fatal("协议 major 不一致时不该受理")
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
		t.Fatalf("拨号失败: %v", err)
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
		t.Fatalf("版本不符是应用层拒绝，不该是连接错误: %v", err)
	}
	if resp.GetAccepted() {
		t.Fatal("agent 低于最低支持版本时不该受理")
	}
	if resp.GetMinSupportedBinaryVersion() != "0.7.3" {
		t.Fatalf("必须回报生效的最低支持版本，好让运维知道该升到哪个版本：%+v", resp)
	}
	if !strings.Contains(resp.GetReason(), "0.7.2") || !strings.Contains(resp.GetReason(), "0.7.3") {
		t.Fatalf("原因要同时点出双方版本：%q", resp.GetReason())
	}
	// 被拒的 agent **不进在线视图**：status 上看不到它，这正是"节点怎么全没了"的现场。
	if _, ok := f.srv.NodeView(testMachineID); ok {
		t.Fatal("被拒的 agent 不该出现在在线视图里")
	}

	// 2) 按迁移说明临时放宽最低支持版本：同一台立刻能连上（升级期间不至于失去可见性）。
	f.srv.cfg.MinAgentVersion = "0.7.2"
	resp, err = client.Hello(ctx, oldAgent)
	if err != nil || !resp.GetAccepted() {
		t.Fatalf("放宽 minAgentVersion 后旧 agent 应当能连上: %v %+v", err, resp)
	}
	if _, ok := f.srv.NodeView(testMachineID); !ok {
		t.Fatal("放宽后它应当回到在线视图里")
	}

	// 3) 旧 agent 不上报身份摘要 → 归属"未知"、可迁移"否"，且原因说清该去升 agent。
	view, _ := f.srv.NodeView(testMachineID)
	st := f.srv.nodeStatusOf(ctx, view, true)
	if st.GetMembership() != string(contract.MembershipUnknown) {
		t.Fatalf("没上报摘要的归属应当是 unknown，实际 %q", st.GetMembership())
	}
	if st.GetMovable() != MovableNo {
		t.Fatalf("归属未知时不该说「能搬」，实际 %q", st.GetMovable())
	}
	if !strings.Contains(st.GetMovableReason(), "agent") {
		t.Fatalf("原因要指出下一步（升 agent），实际 %q", st.GetMovableReason())
	}
}

func TestActionChannelOwnershipAndOnlineView(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kp, certPEM := f.enrolled(t, ctx)
	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer conn.Close()
	client := wire.NewNodeAgentClient(conn)

	resp, err := client.Hello(ctx, helloRequest())
	if err != nil || !resp.GetAccepted() {
		t.Fatalf("Hello 失败: %v %+v", err, resp)
	}
	if _, err := client.Heartbeat(ctx, &wire.HeartbeatRequest{MachineId: testMachineID}); err != nil {
		t.Fatalf("Heartbeat 失败: %v", err)
	}
	view, ok := f.srv.NodeView(testMachineID)
	if !ok || !view.Online || view.HasChannel {
		t.Fatalf("Hello 之后的视图 = %+v (ok=%v)，期望在线且还没有动作流", view, ok)
	}

	// 建立动作流，agent 侧用**生产的那条循环**（contract.ServeActionChannel）。
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("开动作流失败: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- contract.ServeActionChannel(ctx, stream, fakeHandlers{}) }()

	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel
	}, "动作流建立后视图里的 HasChannel 应当为真")

	// 第二条流必须被拒：一条连接一个读者。
	stream2, err := client.ActionChannel(ctx)
	if err == nil {
		_, err = stream2.Recv()
	}
	if code := status.Code(err); code != codes.AlreadyExists {
		t.Fatalf("第二条动作流的码 = %v，期望 AlreadyExists（%v）", code, err)
	}

	// 进度补报会被记进视图。
	states, err := contract.EncodeStates([]contract.ActionState{
		contract.NewActionState("b-1/"+testMachineID+"/facts", contract.ActionFacts, f.now),
	})
	if err != nil {
		t.Fatalf("编码进度失败: %v", err)
	}
	if _, err := client.ReportState(ctx, &wire.ReportStateRequest{MachineId: testMachineID, States: states}); err != nil {
		t.Fatalf("ReportState 失败: %v", err)
	}
	view, _ = f.srv.NodeView(testMachineID)
	if len(view.States) != 1 {
		t.Fatalf("视图里的进度 = %+v，期望 1 条", view.States)
	}

	// 派发一个动作：走的是同一套 GRPCChannel + ServeActionChannel。
	res := f.srv.DispatchTask(ctx, Task{
		BatchID: "b-1", MachineID: testMachineID, Name: testName, Action: contract.ActionFacts,
		Args: contract.FactsArgs{},
	})
	if !res.Ok() {
		t.Fatalf("派发 facts 失败: %+v", res)
	}
	if _, ok := res.Value.(nodefacts.Facts); !ok {
		t.Fatalf("facts 结果类型 = %T", res.Value)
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
		t.Fatalf("拨号失败: %v", err)
	}
	defer conn.Close()
	client := wire.NewNodeAgentClient(conn)
	if _, err := client.Hello(ctx, helloRequest()); err != nil {
		t.Fatalf("Hello 失败: %v", err)
	}
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("开动作流失败: %v", err)
	}
	go func() { _ = contract.ServeActionChannel(ctx, stream, fakeHandlers{}) }()
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel
	}, "等待动作流建立")

	// 未受理：清单里有一台不存在的机器 → 整批拒绝，accepted=0 且逐条给原因。
	resp, err := f.srv.Submit(ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:         []string{testName, "ffffffffffffffffffffffffffffffff"},
		Actions:       []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit 不该以 RPC 错误失败: %v", err)
	}
	if resp.GetAccepted() != 0 || len(resp.GetSkipped()) != 1 {
		t.Fatalf("整批拒绝时 = %+v，期望 accepted=0 且 1 条 skipped", resp)
	}
	if resp.GetBatchId() != "" {
		t.Fatal("整批拒绝不该产生批次 ID")
	}
	if len(f.srv.batches.list()) != 0 {
		t.Fatal("整批拒绝不该在批次注册表里留下东西")
	}

	// 受理：单台 + facts。
	resp, err = f.srv.Submit(ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:         []string{testName},
		Actions:       []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}
	if resp.GetAccepted() != 1 || resp.GetBatchId() == "" {
		t.Fatalf("受理结果 = %+v", resp)
	}
	batchID := resp.GetBatchId()

	waitFor(t, func() bool {
		b, ok := f.srv.batches.get(batchID)
		return ok && !b.isRunning()
	}, "批次应当跑完")

	b, _ := f.srv.batches.get(batchID)
	snap := b.snapshot()
	if snap.GetState() != "succeeded" {
		t.Fatalf("批次状态 = %q，期望 succeeded（%+v）", snap.GetState(), snap)
	}
	if len(snap.GetNodes()) != 1 || snap.GetNodes()[0].GetState() != "done" {
		t.Fatalf("节点进度 = %+v", snap.GetNodes())
	}
	if len(snap.GetNodes()[0].GetActions()) != 1 {
		t.Fatalf("动作进度 = %+v", snap.GetNodes()[0].GetActions())
	}

	// 版本不等必须被拒（move 与 hub 是同一个二进制）。
	_, err = f.srv.Submit(ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b", Nodes: []string{testName},
		ClientVersion: "0.0.1", ProtocolVersion: version.CurrentProtocol().String(),
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("版本不等时的码 = %v，期望 FailedPrecondition", status.Code(err))
	}

	// 批次 ID 撞车必须被拒：同一个 ID 重复提交会让 actionId 撞车。
	b2, err := f.srv.batches.create(BatchSpec{ID: batchID})
	if err == nil {
		t.Fatal("重复批次 ID 应当被拒")
	}
	_ = b2
}

func TestSubmitSocketPermissionsAndStaleDetection(t *testing.T) {
	f := newFixture(t)
	// 路径必须短：unix socket 的 sun_path 有长度上限（macOS 104 字节），
	// t.TempDir() 在 macOS 上很长，直接用会得到 "bind: invalid argument"。
	shortDir, err := os.MkdirTemp("/tmp", "nf-hub")
	if err != nil {
		t.Fatalf("建临时目录失败: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	sock := filepath.Join(shortDir, "hub.sock")
	f.srv.submitPath = sock

	lis, err := f.srv.ListenSubmit()
	if err != nil {
		t.Fatalf("建提交面失败: %v", err)
	}
	info, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("stat socket 失败: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket 权限 = %o，期望 600", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(sock))
	if err != nil {
		t.Fatalf("stat 目录失败: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("目录权限 = %o，期望 700", perm)
	}

	// 已有 hub 在监听：第二个 hub 必须拒绝启动，而不是抢。
	if _, err := f.srv.ListenSubmit(); err == nil {
		t.Fatal("同一个 socket 上第二次监听应当被拒（那意味着两个 hub 在跑）")
	}
	_ = lis.Close()

	// 残留文件（没人监听）会被清掉并重建。
	f.srv.submitSrv = nil
	lis2, err := f.srv.ListenSubmit()
	if err != nil {
		t.Fatalf("清理残留 socket 后应当能重建: %v", err)
	}
	_ = lis2.Close()
}

func TestBatchLockRefusesSecondBatch(t *testing.T) {
	f := newFixture(t)
	if !f.srv.acquireBatch() {
		t.Fatal("第一次抢批次锁应当成功")
	}
	defer f.srv.releaseBatch()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kp, certPEM := f.enrolled(t, ctx)
	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer conn.Close()
	client := wire.NewNodeAgentClient(conn)
	if _, err := client.Hello(ctx, helloRequest()); err != nil {
		t.Fatalf("Hello 失败: %v", err)
	}
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("开动作流失败: %v", err)
	}
	go func() { _ = contract.ServeActionChannel(ctx, stream, fakeHandlers{}) }()
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel
	}, "等待动作流建立")

	resp, err := f.srv.Submit(ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b", Nodes: []string{testName},
		Actions:       []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}
	if resp.GetAccepted() != 0 || len(resp.GetSkipped()) != 1 {
		t.Fatalf("批次锁争用时应整批拒绝：%+v", resp)
	}
	if len(f.srv.batches.list()) != 0 {
		t.Fatal("被拒绝的批次不该留在注册表里（否则 status 会显示一个从没跑过的 running）")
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
		return nil, errors.New("测试处理器只实现了 facts")
	}
}

// enrolled 走完"签凭据 → 入网"，返回之后可用的密钥与证书。
func (f *fixture) enrolled(t *testing.T, ctx context.Context) (*keyPair, []byte) {
	t.Helper()
	if _, _, err := f.srv.IssueEnrollmentToken(testMachineID, false); err != nil {
		t.Fatalf("签发凭据失败: %v", err)
	}
	kp := f.newKeyPair(t, testMachineID)
	resp := f.enroll(t, ctx, mustTokenFile(t, f.tokensDir, testMachineID), kp)
	return kp, resp.GetClientCertPem()
}

func mustTokenFile(t *testing.T, dir, machineID string) identity.TokenFile {
	t.Helper()
	tf, err := identity.LoadTokenFile(filepath.Join(dir, machineID+".yaml"))
	if err != nil {
		t.Fatalf("读凭据失败: %v", err)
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
	t.Fatalf("等待超时：%s", what)
}
