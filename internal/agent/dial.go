package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
)

// 拨号保活参数。与 hub 侧服务端策略相容（hub.AgentKeepaliveMinTime 与此处的约束见 internal/hub/server.go）。
//
//   - clientKeepaliveTime 45s：必须不小于服务端 MinTime（30s），否则服务端以 too_many_pings 断开；
//     余量 15s。同时比常见 NAT / 负载均衡的空闲超时（通常 60s 起）短，让空闲连接在被中间设备
//     静默丢弃之前就有探活流量。
//   - clientKeepaliveTimeout 20s：探活无应答即断开。半开连接的检出时长约为 Time + Timeout（65s），
//     远快于操作系统默认的 TCP 超时。
//   - PermitWithoutStream：心跳是 unary、动作流可能暂不存在，空闲时也要探活。
//
// 保活只是传输层探活，不改变心跳语义：心跳间隔仍由 agent 配置的 heartbeat 决定。
const (
	clientKeepaliveTime    = 45 * time.Second
	clientKeepaliveTimeout = 20 * time.Second
)

// dialConfig 是一次拨号所需的全部输入。
//
// 参数一个个传而不是直接用 rolecfg.Agent：未入网模式下的信任锚来自 **token 文件**而不是配置
// （契约 §2.2："token 文件同时携带 hub CA 证书（或指纹）作为信任锚"），两种模式的输入不同。
// 传一个窄结构体能保证"未入网时绝不会顺手读到 cfg.TrustAnchor 里的空值"。
type dialConfig struct {
	// MachineID 是本机 machine-id。它**不进 TLS**（未入网时不带客户端证书），
	// 只用于应用层的 Hello 与诊断信息：首跳的身份由 token + 预登记 machine-id + 对端 IP 回答。
	MachineID string
	// Hub 是 hub 的 host:port。
	Hub string
	// ClientCert / ClientKey 是已入网后的客户端证书与私钥；两者都为空表示本次
	// **不带客户端证书**（入网首跳，见 Dial 的说明）。只给一个是配置错，直接报错。
	ClientCert string
	ClientKey  string
	// CACertPEM 是信任锚证书的 PEM 内容（已入网时来自 cfg.TrustAnchor.CACert 文件，
	// 未入网时来自 token 文件里的 caCert）。
	CACertPEM []byte
	// Fingerprint 是信任锚的冗余表述（**CA 证书公钥 SPKI 的 sha256**，hex）：非空时
	// 必须与 CACertPEM 里那张 CA 自身的指纹一致，否则拒绝连接。它防的是"读到了错的 CA 文件"。
	Fingerprint string
	// Timeout 是整体拨号超时（含 TLS 握手）；<=0 时用 defaultDialTimeout。
	Timeout time.Duration
}

// DialFunc 是拨号函数。单独成类型的原因：agent 在**两个不同模式下**都要拨号
// （首次入网不带客户端证书、入网后走 mTLS），测试还要能整体替换它，
// 用同一个签名把"怎么拨"这件事收在一处。
type DialFunc func(ctx context.Context, cfg dialConfig) (Pipe, error)

// defaultDialTimeout 是拨号超时。
//
// 为什么必须有：节点上 agent 是 systemd 常驻进程，启动路径上如果卡在一次 TCP 连接上，
// `systemctl start` 会一直不出来，运维看到的是"启动成功但什么都没发生"。
// 10s 足够覆盖跨机房的握手，又短到能让人在几十秒内看到失败。
const defaultDialTimeout = 10 * time.Second

// Dial 建立一条到 hub 的连接。**两种模式都必须带信任锚**：没有信任锚一律报错退出，
// 不存在"不校验证书先连上"这条路径（契约 §2.2 第 2 条：校验信任锚，禁止跳过）。
//
// 【入网首跳：不带客户端证书】契约 §2.2 的原文是"首次 = 不带客户端证书 + hub 用
// VerifyClientCertIfGiven"，这里就照它做：ClientCert/ClientKey 都为空时，
// tls.Config.Certificates **保持为空**，一个字节的身份都不往线上发。
//
//	为什么不能"发一张临时自签证书凑一个身份"：自签证书在协议上不构成任何身份，
//	hub 要认它就必须先信任"任何自签证书"，那等于在入网口给所有人开了一道门。
//	未入网时的身份由**应用层**回答：token 文件（入网凭据）+ 预登记的 machine-id
//	+ 对端 IP；而且首跳上 hub 只该接受 hello/enroll，其余一律拒绝——
//	所以这条连接是"有限的、一次性的"，入网成功后立刻丢掉（见 enroll 与会话循环：
//	落盘的新证书会在**下一次拨号**里生效，见 Run）。
//
// 【已入网：mTLS】ClientCert/ClientKey 都给了才加载并随握手出示；hub 侧用
// RequireAndVerifyClientCert 校验链，身份就是证书 SAN 里的 machine-id。
// 两个只给一个属于配置写漏，直接报错，不猜。
func Dial(ctx context.Context, cfg dialConfig) (Pipe, error) {
	tlsCfg, serverName, err := tlsConfig(cfg)
	if err != nil {
		return nil, err
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultDialTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 不用 grpc.WithBlock：NewClient 下的阻塞语义已被废弃，而"连上了"这件事由下面的
	// waitReady 用连接状态显式判定（连 TLS 握手一起算在内，也受 dialCtx 控制）。
	conn, err := grpc.NewClient(cfg.Hub,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: clientKeepaliveTime, Timeout: clientKeepaliveTimeout, PermitWithoutStream: true}),
		// 消息大小上限：与 hub 服务端**引用同一个常量**（contract.MaxNodeMessageBytes，
		// 依据见那里的实测表）。两边各写一个数就一定会漂移，而漂移的那一天谁也说不清
		// "到底是 hub 拒了还是 agent 拒了"。
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(contract.MaxNodeMessageBytes),
			grpc.MaxCallSendMsgSize(contract.MaxNodeMessageBytes),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to hub %s: %w", cfg.Hub, err)
	}
	if err := waitReady(dialCtx, conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("connecting to hub %s timed out or failed (not ready within %s): %w", cfg.Hub, timeout, err)
	}
	// serverName 已经在 tlsCfg 里；这里只做一次断言，避免"配置好了却忘了用"。
	if serverName == "" {
		_ = conn.Close()
		return nil, fmt.Errorf("cannot extract a host name from hub address %q: TLS verification needs it (certificate SAN must match the actual connection address)", cfg.Hub)
	}
	return newConnPipe(conn), nil
}

// waitReady 等连接进入 READY（含 TLS 握手）。
//
// 为什么不用 grpc.WithBlock：WithBlock 在 *拨号* 时阻塞，而这里想显式受 ctx 控制、
// 并且要把"TLS 握手被信任校验拒绝"这件事当成拨号失败报出来——否则第一次 RPC 才会报错，
// 错误会出现在 Hello/Enroll 的上下文里，排障时会以为是协议问题。
func waitReady(ctx context.Context, conn *grpc.ClientConn) error {
	conn.Connect()
	for {
		st := conn.GetState()
		if st.String() == "READY" {
			return nil
		}
		if !conn.WaitForStateChange(ctx, st) {
			return ctx.Err()
		}
	}
}

// tlsConfig 组装 mTLS 配置：信任锚 + 指纹固定 + 可选的客户端证书。
//
// 返回的 serverName 仅用于调用方断言（真正的校验在 tls.Config 里）。
func tlsConfig(cfg dialConfig) (*tls.Config, string, error) {
	host, _, err := net.SplitHostPort(cfg.Hub)
	if err != nil || strings.TrimSpace(host) == "" {
		return nil, "", fmt.Errorf("hub address %q is not in host:port form: %w (default port 27443, see contract §4)", cfg.Hub, err)
	}
	anchor := strings.TrimSpace(string(cfg.CACertPEM))
	if anchor == "" {
		// 这是"连上了就信"的唯一入口，必须在这里堵死。
		return nil, "", errors.New("no trust anchor (hub CA certificate is empty): refusing to connect. Before the first enrollment the trust anchor comes from the token file, " +
			"after enrollment it comes from trustAnchor.caCert; without either, connecting is not allowed, because skipping verification would let anyone impersonate the hub")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(anchor)) {
		return nil, "", fmt.Errorf("trust anchor is not a usable PEM certificate: %d bytes yield no certificate (common causes: a private key, CSR, DER, or empty file was used as the CA certificate)", len(anchor))
	}

	wantFP := strings.ToLower(strings.TrimSpace(cfg.Fingerprint))
	// 冗余锚：**对信任锚本身**再算一次指纹。
	//
	// 这里刻意**不用对端（服务端）证书算指纹**：信任锚指纹的定义是「CA 公钥 SPKI 的 sha256」
	// （契约 §5；也就是 kubeadm 的 --discovery-token-ca-cert-hash 那个值），拿叶子证书去算
	// 得到的必然是另一个数，于是每一次连接都会被自己拒绝。服务端证书该不该被信，
	// 已经由标准链校验（RootCAs）回答了；指纹这一步回答的是另一个问题：
	//「我读到的这份信任锚，是不是我以为的那份」——防止读到错的 CA 文件。
	//
	// 另一重保险：token 文件里的 caCert/caFingerprint 由 LoadTokenFile 核一遍，
	// agent.yaml 里的 trustAnchor.caCert/fingerprint 在每次拨号时由这里核一遍。
	if wantFP != "" {
		anchorCert, err := identity.ParseCertPEM(cfg.CACertPEM)
		if err != nil {
			return nil, "", fmt.Errorf("verifying the trust anchor fingerprint requires parsing the trust anchor certificate first: %w", err)
		}
		got, err := identity.Fingerprint(identity.EncodeCertPEM(anchorCert.Raw))
		if err != nil {
			return nil, "", fmt.Errorf("failed to compute trust anchor certificate fingerprint: %w", err)
		}
		if !strings.EqualFold(got, wantFP) {
			return nil, "", fmt.Errorf("trust anchor certificate fingerprint %s does not match the configured %s: refusing to connect. "+
				"this means the local CA file is not the one the configuration points to (wrong backup, modified, or CA replaced without updating the config); "+
				"continuing would hand the choice of which hub to trust to an uncontrolled file", got, wantFP)
		}
	}

	out := &tls.Config{
		MinVersion: tls.VersionTLS13, // 契约 §1：TCP + TLS 1.3。
		RootCAs:    pool,
		// ServerName 用 hub 地址里的主机名/IP：证书 SAN 必须与它匹配。
		// 之所以不额外提供「跳过主机名」的开关：那会让 SAN 里写 0.0.0.0 或随便一个域名
		// 也能连上，而「连的是不是真 hub」正是这一步要回答的问题。
		ServerName: host,
	}

	switch {
	case cfg.ClientCert == "" && cfg.ClientKey == "":
		// 入网首跳：**不带客户端证书**（契约 §2.2；理由见 Dial 的说明）。
		// 这里刻意什么都不设置：Certificates 留空，TLS 握手就不会带 Certificate 消息，
		// hub 侧的 VerifyClientCertIfGiven 因此看到的就是"未入网"这一种形态。
		// 注意 MachineID 在这里**用不上**：首跳的身份是应用层的事（token + 预登记 machine-id）。
	case cfg.ClientCert == "" || cfg.ClientKey == "":
		return nil, "", fmt.Errorf("client certificate and private key must be provided together (cert=%q key=%q): providing only one means the config is incomplete, "+
			"identity must not be guessed from the other half", cfg.ClientCert, cfg.ClientKey)
	default:
		cert, err := tls.LoadX509KeyPair(cfg.ClientCert, cfg.ClientKey)
		if err != nil {
			return nil, "", fmt.Errorf("failed to load client certificate %s / private key %s: %w (they must be a matching pair; private key permissions should be 0600)",
				cfg.ClientCert, cfg.ClientKey, err)
		}
		out.Certificates = []tls.Certificate{cert}
	}
	return out, host, nil
}

// readTrustAnchor 读信任锚文件。
func readTrustAnchor(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read trust anchor certificate %s: %w (it is the only basis for the agent to confirm the peer is the hub; without it, refusing to connect)", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, fmt.Errorf("trust anchor certificate %s is an empty file: an empty trust anchor is equivalent to no verification, refusing to connect", path)
	}
	return data, nil
}
