package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件只测 `Dial` 这一件事：**拨号时的信任判断**。
//
// 为什么不复用 bufconn 上那个假 hub：假 hub 的 dial 是注入进去的替身，
// 它绕开的正是这里要证明的东西（信任锚、指纹固定、无证书时怎么连）。
// 因此这些用例起一个**真的 TLS 服务端**、真的拨 TCP——代价是几条用例里有真实握手，
// 收益是"没有信任锚不许连"这句话是被执行出来的，而不是被注释声明出来的。

// dialTestHub 是只服务于 Dial 的最小 hub：能完成 TLS 握手、能回答一次 Hello
// （用来证明"连接真的能用"），并把对端证书里的 machine-id 记下来。
type dialTestHub struct {
	wire.UnimplementedNodeAgentServer

	ca     *identity.CA
	lis    net.Listener
	srv    *grpc.Server
	seenID chan string
	// seenPeers 记录每次 Hello 看到的对端身份形态（带缓冲，供用例读取）。
	seenPeers chan dialPeer
	requireC  bool
}

// dialPeer 是一次 Hello 里可观测到的对端身份形态。
type dialPeer struct {
	// certs 是对端出示的证书张数（0 = 完全没带客户端证书）。
	certs int
	// verifiedID 只在证书链校验通过时才有值。
	verifiedID string
}

// newDialTestHub 起一个连接本地回环地址的真 hub。
//
// requireClientCerts=true 时要求并校验客户端证书链（用于证明"带正式证书"这一侧的握手真的成立）；
// false 时只要求出示（未入网模式的临时自签证书链校验必然失败，见 dial 里的说明）。
func newDialTestHub(t *testing.T, ca *identity.CA, requireClientCerts bool) *dialTestHub {
	t.Helper()
	serverCertPEM, serverKeyPEM, err := ca.IssueServer([]string{"127.0.0.1"}, testLeafYear)
	if err != nil {
		t.Fatalf("签发测试服务端证书失败: %v", err)
	}
	serverCert, err := tls.X509KeyPair(serverCertPEM, serverKeyPEM)
	if err != nil {
		t.Fatalf("装载测试服务端证书失败: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca.CertPEM) {
		t.Fatal("测试 CA 证书无法进证书池")
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		MinVersion:   tls.VersionTLS13,
		// 契约 §2.2 的 hub 侧形态：不带客户端证书也要能握手（入网首跳），
		// 但一旦带了就必须能验到本 CA 的链上。
		ClientAuth: tls.VerifyClientCertIfGiven,
		ClientCAs:  pool,
	}
	if requireClientCerts {
		// 已入网端口：必须出示并校验链。用它断言"入网之后的连接真的是 mTLS"。
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听回环地址失败: %v", err)
	}
	h := &dialTestHub{ca: ca, lis: lis, seenPeers: make(chan dialPeer, 8), requireC: requireClientCerts}
	h.srv = grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsCfg)))
	wire.RegisterNodeAgentServer(h.srv, h)
	go func() { _ = h.srv.Serve(lis) }()
	t.Cleanup(func() {
		h.srv.Stop()
		_ = lis.Close()
	})
	return h
}

func (h *dialTestHub) addr() string { return h.lis.Addr().String() }

func (h *dialTestHub) Hello(ctx context.Context, _ *wire.HelloRequest) (*wire.HelloResponse, error) {
	h.seenPeers <- dialPeer{certs: peerCertCountOf(ctx), verifiedID: verifiedIDOf(ctx)}
	return &wire.HelloResponse{Accepted: true, HubBinaryVersion: "9.9.9"}, nil
}

// TestDialRequiresTrustAnchor 验证"没有信任锚一律报错"（契约 §2.2 第 2 条）。
//
// 覆盖两种入口：读信任锚文件（readTrustAnchor）与组装 TLS 配置（tlsConfig）。
// 两者都必须拒绝——只堵住其中一个，"没读到"与"读到空的"就各是一条通路。
func TestDialRequiresTrustAnchor(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-ca.crt")
	empty := filepath.Join(dir, "empty-ca.crt")
	if err := os.WriteFile(empty, []byte("\n  \n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 入口一：路径上没有东西。
	if _, err := readTrustAnchor(missing); err == nil {
		t.Fatal("信任锚文件不存在时必须报错")
	} else if !strings.Contains(err.Error(), "读信任锚证书") {
		t.Fatalf("错误里应当说明读不到信任锚：%v", err)
	}
	// 入口二：文件在，但内容是空白。
	if _, err := readTrustAnchor(empty); err == nil {
		t.Fatal("信任锚文件是空的时候必须报错")
	} else if !strings.Contains(err.Error(), "空文件") {
		t.Fatalf("错误里应当说明文件是空的：%v", err)
	}

	// 入口三：调用方直接把空内容交进来（配置里写了 caCert 但值忘了填）。
	_, err := Dial(context.Background(), dialConfig{
		MachineID: testMachine,
		Hub:       testHubAddr,
		CACertPEM: []byte("  \n"),
		Timeout:   200 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("空信任锚必须拒绝拨号")
	}
	if !strings.Contains(err.Error(), "没有信任锚") {
		t.Fatalf("错误里应当说明没有信任锚：%v", err)
	}

	// 入口四：内容看着像 PEM，但不是证书（把私钥当 CA 投放是常见的手误）。
	_, err = Dial(context.Background(), dialConfig{
		MachineID: testMachine,
		Hub:       testHubAddr,
		CACertPEM: makeLeafKeyPEM(t),
		Timeout:   200 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("信任锚不是证书时必须拒绝拨号")
	}
	if !strings.Contains(err.Error(), "不是可用的 PEM 证书") {
		t.Fatalf("错误里应当说明这不是可用的 CA 证书：%v", err)
	}
}

// TestDialRejectsForeignTrustAnchor 验证信任锚与 hub 出示的证书不匹配时握手失败。
//
// 这是"连上了就信"的反面：agent 手里有一份**别的** CA（换过 hub 没同步配置、
// 或者有人把一份自签 CA 塞进了 trustAnchor），此时必须连不上。
func TestDialRejectsForeignTrustAnchor(t *testing.T) {
	hubCA, err := identity.NewCA("nodeferry-real-hub-ca")
	if err != nil {
		t.Fatal(err)
	}
	hub := newDialTestHub(t, hubCA, false)
	foreignCA, err := identity.NewCA("nodeferry-foreign-ca")
	if err != nil {
		t.Fatal(err)
	}

	_, err = Dial(context.Background(), dialConfig{
		MachineID: testMachine,
		Hub:       hub.addr(),
		CACertPEM: foreignCA.CertPEM,
		Timeout:   500 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("信任锚不是 hub 的签发者时必须连不上，实际连上了")
	}
	// 真 hub 的 CA 必须能连上：否则上面那条断言可能只是因为"这条用例里什么都没连上"。
	pipe, err := Dial(context.Background(), dialConfig{
		MachineID: testMachine,
		Hub:       hub.addr(),
		CACertPEM: hubCA.CertPEM,
		Timeout:   3 * time.Second,
	})
	if err != nil {
		t.Fatalf("用正确的信任锚应当连得上: %v", err)
	}
	_ = pipe.Close()
}

// TestDialPinsTrustAnchorFingerprint 验证指纹固定：配置里写了 fingerprint 时，
// 信任锚证书自身的指纹必须与它一致，否则拒绝连接。
func TestDialPinsTrustAnchorFingerprint(t *testing.T) {
	hubCA, err := identity.NewCA("nodeferry-real-hub-ca")
	if err != nil {
		t.Fatal(err)
	}
	hub := newDialTestHub(t, hubCA, false)
	otherCA, err := identity.NewCA("nodeferry-other-ca")
	if err != nil {
		t.Fatal(err)
	}
	wrongFP, err := identity.Fingerprint(otherCA.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	rightFP, err := identity.Fingerprint(hubCA.CertPEM)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Dial(context.Background(), dialConfig{
		MachineID:   testMachine,
		Hub:         hub.addr(),
		CACertPEM:   hubCA.CertPEM,
		Fingerprint: wrongFP,
		Timeout:     500 * time.Millisecond,
	}); err == nil {
		t.Fatal("指纹与信任锚不符时必须拒绝连接")
	} else if !strings.Contains(err.Error(), "信任锚证书的指纹") {
		t.Fatalf("错误里应当说明是信任锚指纹不符：%v", err)
	}

	for _, fp := range []string{rightFP, strings.ToUpper(rightFP)} {
		pipe, err := Dial(context.Background(), dialConfig{
			MachineID:   testMachine,
			Hub:         hub.addr(),
			CACertPEM:   hubCA.CertPEM,
			Fingerprint: fp,
			Timeout:     3 * time.Second,
		})
		if err != nil {
			t.Fatalf("指纹 %s 与信任锚一致，应当连得上: %v", fp, err)
		}
		_ = pipe.Close()
	}
}

// TestDialUnenrolledSendsNoClientCertificate 验证入网首跳**一个字节的身份都不发**（契约 §2.2 定稿要求 A）。
//
// 断言分三件，缺一不可：
//   - 握手能成功（不带客户端证书不是"连不上"）；
//   - 服务端看到的客户端证书张数是 0（没有临时自签证书这种东西）；
//   - Hello 这个应用层 RPC 仍然能到达（首跳可达面是 hello/enroll，身份由 token + 预登记
//     machine-id + 对端 IP 在应用层回答）。
func TestDialUnenrolledSendsNoClientCertificate(t *testing.T) {
	hubCA, err := identity.NewCA("nodeferry-real-hub-ca")
	if err != nil {
		t.Fatal(err)
	}
	hub := newDialTestHub(t, hubCA, false)

	pipe, err := Dial(context.Background(), dialConfig{
		MachineID: testMachine,
		Hub:       hub.addr(),
		CACertPEM: hubCA.CertPEM,
		Timeout:   3 * time.Second,
	})
	if err != nil {
		t.Fatalf("入网首跳应当能连上 hub（不带客户端证书）: %v", err)
	}
	defer pipe.Close()

	if _, err := pipe.Hello(context.Background(), helloRequest(testMachine, nil)); err != nil {
		t.Fatalf("入网首跳上的 Hello 应当到达应用层: %v", err)
	}
	select {
	case peer := <-hub.seenPeers:
		if peer.certs != 0 {
			t.Fatalf("入网首跳不该出示任何客户端证书，实际出示了 %d 张", peer.certs)
		}
		if peer.verifiedID != "" {
			t.Fatalf("入网首跳不该有「经校验的身份」，实际 %q", peer.verifiedID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("5s 内没有收到 Hello")
	}
}

// TestDialEnrolledModeUsesIssuedCert 验证入网之后的模式：用 hub 签发的客户端证书走 mTLS，
// 服务端**校验客户端证书链**（RequireAndVerifyClientCert）也能通过。
func TestDialEnrolledModeUsesIssuedCert(t *testing.T) {
	hubCA, err := identity.NewCA("nodeferry-real-hub-ca")
	if err != nil {
		t.Fatal(err)
	}
	hub := newDialTestHub(t, hubCA, true)

	certPEM, keyPEM := makeLeaf(t, hubCA, testMachine, 0)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "agent.crt")
	keyPath := filepath.Join(dir, "agent.key")
	if err := identity.SaveCertKey(certPath, keyPath, certPEM, keyPEM); err != nil {
		t.Fatalf("落测试客户端证书失败: %v", err)
	}

	pipe, err := Dial(context.Background(), dialConfig{
		MachineID:  testMachine,
		Hub:        hub.addr(),
		ClientCert: certPath,
		ClientKey:  keyPath,
		CACertPEM:  hubCA.CertPEM,
		Timeout:    3 * time.Second,
	})
	if err != nil {
		t.Fatalf("已入网模式应当能通过服务端链校验: %v", err)
	}
	defer pipe.Close()

	if _, err := pipe.Hello(context.Background(), helloRequest(testMachine, nil)); err != nil {
		t.Fatalf("Hello 应当成功: %v", err)
	}
	select {
	case peer := <-hub.seenPeers:
		if peer.certs != 1 {
			t.Fatalf("已入网模式应当出示 1 张客户端证书，实际 %d 张", peer.certs)
		}
		// 服务端用 RequireAndVerifyClientCert，链必须验过：这就是"会话真的跑在 mTLS 上"。
		if peer.verifiedID != testMachine {
			t.Fatalf("hub 侧应当验到身份 %s，实际 %q", testMachine, peer.verifiedID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("5s 内没有收到 Hello")
	}
}

// TestDialRejectsHalfClientIdentity 验证"只配了证书或只配了私钥"必须当场报错。
//
// 为什么不做"用另一半猜"的容错：半套凭据意味着配置文件被改坏了，
// 静默按另一半连上去会让"到底用的哪张证书"变成一个没人说得清的问题。
func TestDialRejectsHalfClientIdentity(t *testing.T) {
	hubCA, err := identity.NewCA("nodeferry-real-hub-ca")
	if err != nil {
		t.Fatal(err)
	}
	hub := newDialTestHub(t, hubCA, false)

	_, err = Dial(context.Background(), dialConfig{
		MachineID:  testMachine,
		Hub:        hub.addr(),
		ClientCert: filepath.Join(t.TempDir(), "only-cert.crt"),
		CACertPEM:  hubCA.CertPEM,
		Timeout:    300 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("只给了证书没给私钥时必须报错")
	}
	if !strings.Contains(err.Error(), "必须同时提供") {
		t.Fatalf("错误里应当说明证书与私钥必须成对：%v", err)
	}
}

// TestDialReportsUnimplementedOverRealConnection 验证拨号拿到的管道是**真的能用**：
// 对端没有实现该 RPC 时，拿回来的是 gRPC 的 Unimplemented，而不是连接层面的失败。
//
// 这条断言的价值在于区分两种"失败"：连不上（Unavailable）与连上了但对面不会做这个动作
// （Unimplemented）。后者说明 TLS 握手、HTTP/2、帧往返都通了。
func TestDialReportsUnimplementedOverRealConnection(t *testing.T) {
	hubCA, err := identity.NewCA("nodeferry-real-hub-ca")
	if err != nil {
		t.Fatal(err)
	}
	// 这个 hub 不注册任何服务，所有 RPC 都是 Unimplemented。
	serverCertPEM, serverKeyPEM, err := hubCA.IssueServer([]string{"127.0.0.1"}, testLeafYear)
	if err != nil {
		t.Fatal(err)
	}
	serverCert, err := tls.X509KeyPair(serverCertPEM, serverKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		MinVersion:   tls.VersionTLS13,
		// 与契约 §2.2 一致：不带客户端证书也要能握手（入网首跳没有客户端证书）。
		ClientAuth: tls.VerifyClientCertIfGiven,
	})))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.Stop(); _ = lis.Close() })

	pipe, err := Dial(context.Background(), dialConfig{
		MachineID: testMachine,
		Hub:       lis.Addr().String(),
		CACertPEM: hubCA.CertPEM,
		Timeout:   3 * time.Second,
	})
	if err != nil {
		t.Fatalf("应当能连上: %v", err)
	}
	defer pipe.Close()

	_, err = pipe.Hello(context.Background(), helloRequest(testMachine, nil))
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("对面没有实现 Hello 时应当回 Unimplemented，实际 %v", err)
	}
}

// mustReadFile 读文件；读不到就直接失败（这些路径都是用例自己造的）。
func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", path, err)
	}
	return data
}

// makeLeafKeyPEM 生成一份"像 PEM 但不是 CA 证书"的内容（私钥）供信任锚用例使用。
func makeLeafKeyPEM(t *testing.T) []byte {
	t.Helper()
	ca, err := identity.NewCA("nodeferry-unused-ca")
	if err != nil {
		t.Fatal(err)
	}
	return ca.KeyPEM
}

// peerCertCountOf 返回对端出示的证书张数（0 = 没带客户端证书）。
func peerCertCountOf(ctx context.Context) int {
	if info, ok := peerTLSInfo(ctx); ok {
		return len(info.State.PeerCertificates)
	}
	return 0
}

// verifiedIDOf 返回**证书链已校验通过**的客户端身份。
//
// VerifyClientCertIfGiven 下，带了一张链验不过的证书会直接握手失败，因此能走到这里
// 且 VerifiedChains 非空，就等价于"这条连接的身份是 CA 签发并被服务端验过的"。
func verifiedIDOf(ctx context.Context) string {
	info, ok := peerTLSInfo(ctx)
	if !ok || len(info.State.VerifiedChains) == 0 || len(info.State.PeerCertificates) == 0 {
		return ""
	}
	id, err := identity.MachineIDFromCert(info.State.PeerCertificates[0])
	if err != nil {
		return ""
	}
	return id
}
