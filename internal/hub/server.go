package hub

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/notify"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// logger 是本包用到的最小日志面（与 internal/agent 同形）。
//
// 用接口而不是直接 *slog.Logger：测试要一个什么都不做的实现，而生产路径注入的
// 永远是 *slog.Logger（rolecfg 的 Log.Logger 是唯一构造入口）。
type logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// Options 是 hub 的全部输入。
type Options struct {
	// Config 是 U0 提供的 hub 角色配置。它应当**已经被校验过**（rolecfg.LoadHub 做这件事），
	// 因此 New 不重复跑一遍整体校验——那只会让"配置哪里错"有两个答案。
	Config rolecfg.Hub
	// Log 是日志口；nil = 丢弃（测试用）。
	Log logger
	// Now 可注入，用于把在线视图与证书有效期钉在确定的时刻。
	Now func() time.Time
	// OfflineAfter 覆盖离线判定窗口；零值 = 3 × 默认心跳（契约 §3.2）。
	//
	// 为什么由 hub 定而不是问 agent：心跳间隔是**每台 agent 自己的配置**，hub 拿不到；
	// 契约把默认值与"连续 3 次未收到即判离线"一起冻住了，这里按默认值算窗口。
	// 单个测试要压缩时钟，就把它调小。
	OfflineAfter time.Duration
	// TokensDir 覆盖入网凭据目录；空 = rolecfg.EnrollTokensDir()。
	TokensDir string
	// SubmitSocketPath 覆盖提交面 socket；空 = rolecfg.SocketPath()（与 move 侧同一份默认值）。
	SubmitSocketPath string
	// ConfigPath 是 nodeferry.yaml 的磁盘路径；非空时启用 identity（enrolled/revoked/allowedCIDRs）
	// 与 minAgentVersion 的按文件变更热加载。
	ConfigPath string
}

// Server 是执行机侧的常驻进程。
type Server struct {
	// 嵌入未实现体：proto 将来新增 RPC 时，默认回答 Unimplemented 而不是被静默放行，
	// 也不会让本类型因为少一个方法就编译不过（"先能编译"与"实现对不对"是两件事）。
	wire.UnimplementedNodeAgentServer
	wire.UnimplementedHubSubmitServer

	opts Options
	cfg  rolecfg.Hub

	reg *registry.Registry
	ca  *identity.CA
	// caPEM 是 hub CA 证书的 PEM：它是入网响应里的信任锚，也是 token 文件里要带的那一份。
	caPEM []byte

	sessions *sessions
	tokens   *tokenStore
	issued   *issuances

	// allowed / allowedText 是启动时解析好的入网网段门禁（运行期热加载通过 policyRL 读取）。
	allowed     []*net.IPNet
	allowedText string
	policyRL    *policyReloader

	log logger
	now func() time.Time

	mu        sync.Mutex
	grpcSrv   *grpc.Server
	submitSrv *grpc.Server

	// submitPath 是提交面 socket 的落点（空 = rolecfg.SocketPath()）。
	submitPath string
	// prepSem 是 prep 的"写入拍"许可池（全局）：prep 会重启 containerd，
	// 因此它的宽度比窗口窄一档（limits.prepConcurrency），且与批次无关——重启是节点行为，
	// 不因为"这次是一个批次"而变得可以同时发生。
	prepSem *semaphore
	batches *batches
	// sender 投递批次结束通知；未配置 notify 时为 nil。
	sender *notify.Sender
	// clusters 是集群客户端缓存（就绪核对读源集群 Node、切片2 装配参数要用）。
	clusters *clusterCache
	// sourceNodes 是"按集群名取读节点能力"的接缝：生产路径是缓存里的 cluster.Client，
	// 测试可以替掉它（集群 API 没法在单测里真起来，而判据必须能测）。
	sourceNodes func(cluster string) (nodeReader, error)
	// sourcePods 是"按集群名取读 Pod 列表能力"的接缝（业务负载判据用；生产路径是缓存里的 cluster.Client）。
	sourcePods func(cluster string) (podReader, error)
	// tokenWriter 是"按集群名取签发/删除引导 token 能力"的接缝（同上：集群 API 在单测里
	// 起不来，而"凭据怎么装进参数里"必须能测——它是窗口里唯一一份真凭据）。
	tokenWriter func(cluster string) (clusterTokenWriter, error)
	// nodePruner 是"按集群名取读/删 Node 对象能力"的接缝（同上：集群 API 在单测里起不来，
	// 而"删哪个对象、什么时候删、什么情况下**不**删"必须能测——这是 hub 唯一一处主动
	// 改动集群侧状态的地方）。
	nodePruner func(cluster string) (nodePruneClient, error)
	// runtimeFetch 是"按集群名现取运行时配置（只读 Pod）"的接缝（同上）。
	runtimeFetch runtimeFetchFunc
	// gateFails 是全量门禁判据的接缝（nil 时生产路径走 gate.Fails）。
	gateFails gateFailsFunc
	// prePrepGateFails 是含 prep 批次在决策拍用的硬前提门禁接缝（nil 时：
	// 若 gateFails 未被测试替换，生产路径走 gate.PrePrepFails；否则沿用测试注入的 gateFails）。
	prePrepGateFails gateFailsFunc
	// targetVersion 是"读目标集群 apiserver 版本"的接缝（生产路径 = 缓存里的 cluster.Client）。
	targetVersion targetVersionFunc
	// ciliumCheck 是"判目标集群侧 Cilium IPAM 归属"的接缝（生产路径 = 缓存里的 cluster.Client）。
	ciliumCheck ciliumCheckFunc
	// ciliumReaders 是"按集群名取 Cilium 读取能力"的接缝（生产路径 = cachedCiliumReader），单测用它摆读取序列。
	ciliumReaders func(cluster string) (ciliumReader, error)
	// gpuWarnings 是"判 GPU 风险告知"的接缝（生产路径 = 缓存里的 cluster.Client）。
	gpuWarnings gpuWarningsFunc

	// batchMu / batchRunning 是批次锁（契约 contract-submit.md §3.2 第 6 条）。
	// 用"锁 + 标志"而不是信号量：允许并行批次就等于允许两次迁移同时动机器。
	batchMu        sync.Mutex
	batchRunning   bool
	batchRunningID string

	// startedAt 是本进程的启动时刻。
	//
	// 为什么要把它上线：批次运行态只活在内存里，hub 重启即丢——运维看到"批次没了"时的
	// 第一个问题就是"hub 是不是刚重启过"。这一行字比任何解释都直接。
	startedAt time.Time
}

// offlineAfterDefault 是离线判定窗口：默认心跳 × 3（契约 §3.2）。
//
// 用 rolecfg 的常量而不是在这里另写一个 45s：心跳 × 3 就是"节点死了多久才被发现"，
// 这个口径只该有一处。agent 侧的上界校验用的也是同一组分隔。
const offlineAfterDefault = 3 * rolecfg.DefaultHeartbeat

// gracefulStopTimeout 是收到取消信号后等待在途 RPC 收尾的上限。
//
// 为什么不是"直接 Stop"：正在跑的 Join 一旦被切断，节点会停在窗口里——而窗口内只能
// 向前，agent 会按本地进度自己走完，但 hub 这边就会拿到一堆"未知"。等几秒让在途调用
// 落地，比事后对账便宜得多。
const gracefulStopTimeout = 5 * time.Second

// normalizeLog 把"没给日志"的两种写法都归一成丢弃式日志。
//
// 为什么不能只判 `opts.Log == nil`：日志口是接口，而调用方常常把一个**具体类型为指针**的
// 空值塞进来（`LocalHub{Log: nil}` 里的 `*slog.Logger`）。这种"带类型的 nil"在接口里
// **不等于 nil**，于是 `opts.Log == nil` 判不出来，第一次 `s.log.Info(...)` 就是
// nil 指针解引用——真机上 `agent install` 把执行机自己算进目标时就是这么崩的
// （`hub token issue` 的进程内路径，见 internal/lifecycle/agentinstall.go 的 LocalHub）。
func normalizeLog(l logger) logger {
	if l == nil {
		return discardLogger{}
	}
	if v := reflect.ValueOf(l); v.Kind() == reflect.Ptr && v.IsNil() {
		return discardLogger{}
	}
	return l
}

// New 构造 hub：加载 CA、集群注册表与入网凭据目录，准备好在线视图。
//
// 它**不监听、也不注册 gRPC 服务**：监听是 Serve 的事，注册在 GRPCServer 里懒做。
// 这样测试可以在 bufconn 上跑完整服务端，而不必占一个真实端口。
func New(opts Options) (*Server, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.OfflineAfter <= 0 {
		opts.OfflineAfter = offlineAfterDefault
	}
	if opts.TokensDir == "" {
		dir, err := rolecfg.EnrollTokensDir()
		if err != nil {
			return nil, err
		}
		opts.TokensDir = dir
	}
	opts.Log = normalizeLog(opts.Log)

	cfg := opts.Config
	// 整体校验一遍：CLI 走 rolecfg.LoadHub 时已经校验过，但 New 是**公开入口**
	// （测试、将来的内嵌用法都会直接调它）。配置错了在这里失败，好过 hub 起来之后
	// 用 0 宽的信号量把自己锁死——那种错误现场没有任何一句话指向配置。
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if len(cfg.Clusters) == 0 {
		return nil, errors.New("no clusters in hub config: migration must know \"where from and where to\", " +
			"first run `nodeferry config init <kubeconfig>` to register the clusters (contract contract-identity-protocol.md §5)")
	}
	reg, err := registry.New(cfg.Clusters)
	if err != nil {
		return nil, err
	}
	ca, err := identity.LoadCA(cfg.PKI.CACert, cfg.PKI.CAKey)
	if err != nil {
		return nil, fmt.Errorf("failed to load hub CA (if the files are missing, run `nodeferry hub init` or `nodeferry ca init`; if they exist but do not match, check them: `hub cert renew` keeps the CA and cannot fix a CA mismatch): %w", err)
	}
	caPEM, err := os.ReadFile(cfg.PKI.CACert)
	if err != nil {
		return nil, fmt.Errorf("failed to read hub CA certificate %s: %w", cfg.PKI.CACert, err)
	}

	sender, err := newSender(cfg.Notify, opts.Log)
	if err != nil {
		return nil, err
	}
	allowed, allowedText := cfg.Identity.AllowedNetworks()
	srv := &Server{
		opts:        opts,
		cfg:         cfg,
		reg:         reg,
		ca:          ca,
		caPEM:       caPEM,
		sessions:    newSessions(opts.Now, opts.OfflineAfter),
		tokens:      newTokenStore(opts.TokensDir),
		issued:      newIssuances(),
		batches:     newBatches(opts.Now),
		sender:      sender,
		prepSem:     newSemaphore(cfg.Limits.PrepConcurrency),
		clusters:    newClusterCache(),
		submitPath:  strings.TrimSpace(opts.SubmitSocketPath),
		allowed:     allowed,
		allowedText: strings.Join(allowedText, ", "),
		log:         opts.Log,
		now:         opts.Now,
		startedAt:   opts.Now(),
	}
	srv.policyRL = newPolicyReloader(opts.ConfigPath, cfg, srv)
	srv.sourceNodes = srv.cachedSourceNodes
	srv.sourcePods = srv.cachedSourcePods
	srv.tokenWriter = srv.cachedTokenWriter
	srv.nodePruner = srv.cachedNodePruner
	srv.runtimeFetch = srv.fetchRuntimeConfig
	srv.targetVersion = srv.cachedTargetVersion
	srv.ciliumCheck = srv.cachedCiliumCheck
	srv.ciliumReaders = srv.cachedCiliumReader
	srv.gpuWarnings = srv.cachedGPUWarnings
	return srv, nil
}

// Config 返回构造时用的配置（只读用途：CLI 要把"读的是哪一份"打进提示）。
func (s *Server) Config() rolecfg.Hub { return s.cfg }

// Registry 返回集群注册表。
func (s *Server) Registry() *registry.Registry { return s.reg }

// NodeView 取一台机器的在线视图快照。
func (s *Server) NodeView(machineID string) (NodeView, bool) { return s.sessions.view(machineID) }

// TLSConfig 组装 hub 的服务端 mTLS 配置。
//
// 两处刻意的选择：
//
//   - `ClientAuth: VerifyClientCertIfGiven`——入网首跳的 agent 手里还没有证书
//     （契约 §2.2 的修订记录：首跳不带客户端证书，hub 用这个模式，进而"没有已校验链"
//     在应用层是**显式可判**的）。若改成 RequireAnyClientCert，握手层就放弃了链校验，
//     链校验必须在应用层再写第二份，而任何一个漏检的 RPC 都会静默放行。
//   - `MinVersion: TLS 1.3`——契约 §1 定死的传输要求。
//   - 服务端证书由 GetCertificate 热加载（见 certReloader），续期后不重启。
func (s *Server) TLSConfig() (*tls.Config, error) {
	rl, err := newCertReloader(s.cfg.PKI.ServerCert, s.cfg.PKI.ServerKey, s)
	if err != nil {
		return nil, fmt.Errorf("failed to load hub server certificate %s / key %s: %w (if the files are missing, run `nodeferry hub init` or `nodeferry ca init`; if both exist but do not match, run `nodeferry hub cert renew` to re-sign the server certificate with the existing CA)",
			s.cfg.PKI.ServerCert, s.cfg.PKI.ServerKey, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(s.caPEM) {
		return nil, fmt.Errorf("hub CA certificate %s yields no certificates: client chain validation would degrade into rejecting every agent", s.cfg.PKI.CACert)
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: rl.get,
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      pool,
	}, nil
}

// certCheckInterval 是服务端证书文件的重查间隔（包内变量，只为测试缩短；不是配置项）。
var certCheckInterval = 5 * time.Second

// certReloader 是 tls.Config.GetCertificate：到期才比对证书与私钥文件的 size+mtime，变了才重新配对加载。
// 配对失败（如两次 rename 之间的中间态）时沿用上一份证书、握手照常成功，并且只在"好→坏"时记一条 warn。
// 日志口用到时才从 srv 取：测试会在服务起来后替换 s.log，构造时读它就是数据竞争。
type certReloader struct {
	certPath, keyPath string
	srv               *Server

	mu   sync.Mutex
	cur  *tls.Certificate
	sig  string
	next time.Time
	bad  bool
}

func newCertReloader(certPath, keyPath string, s *Server) (*certReloader, error) {
	sig := fileSig(certPath, keyPath) // 先取签名、后加载：加载期间被 rename 的话下次会再看到变化
	cert, err := loadServerPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	return &certReloader{certPath: certPath, keyPath: keyPath, srv: s, cur: cert, sig: sig}, nil
}

// get 是 GetCertificate 的实现。
func (r *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if now.Before(r.next) {
		return r.cur, nil
	}
	r.next = now.Add(certCheckInterval)
	sig := fileSig(r.certPath, r.keyPath)
	if sig == r.sig {
		return r.cur, nil
	}
	r.sig = sig
	cert, err := loadServerPair(r.certPath, r.keyPath)
	if err != nil {
		if !r.bad {
			r.bad = true
			r.srv.log.Warn("hub server certificate reload failed; keep serving the previous certificate", "certificate", r.certPath, "err", err)
		}
		return r.cur, nil
	}
	r.cur, r.bad = cert, false
	r.srv.log.Info("hub server certificate reloaded", "serial", cert.Leaf.SerialNumber.String(), "notAfter", cert.Leaf.NotAfter.UTC().Format(time.RFC3339))
	return cert, nil
}

// loadServerPair 读一对证书/私钥并解析叶子（日志要用 Leaf）。
func loadServerPair(certPath, keyPath string) (*tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	if cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0]); err != nil {
		return nil, err
	}
	return &cert, nil
}

// fileSig 用 size+mtime 判断文件是否变过；续期落盘用 rename，必然改 mtime。读不到的文件记作 missing。
func fileSig(paths ...string) string {
	var sig strings.Builder
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil {
			fmt.Fprintf(&sig, "%d:%d;", fi.Size(), fi.ModTime().UnixNano())
		} else {
			sig.WriteString("missing;")
		}
	}
	return sig.String()
}

// AgentKeepaliveMinTime 是 agent 通道允许的客户端探活最小间隔（服务端 EnforcementPolicy.MinTime）。
//
// 为什么公开：agent 侧 keepalive 的 Time 必须不小于它，否则服务端以 too_many_pings 断开连接，
// 节点会反复断连。internal/agent 的测试断言这一点，只改其中一边会让那条测试变红。
const AgentKeepaliveMinTime = 30 * time.Second

// channelTiming 是 hub 两个 gRPC 服务端（agent 通道与提交面）的连接层参数。
//
// 为什么要显式设置：grpc 默认值对这里都不合适——服务端探活默认 2h 才发一次，半开连接只能等
// 操作系统的 TCP 超时才被发现；握手默认 120s 才超时，未完成握手的连接可以长时间占用资源；
// 单连接并发流默认不设上限。
//
// 取值依据：
//   - KeepaliveTime 60s / KeepaliveTimeout 20s：空闲 60s 探一次，20s 无应答即断开。agent 侧
//     Time 为 45s，比它短，所以探活实际由客户端发起，服务端只兜底。
//   - KeepaliveMinTime = AgentKeepaliveMinTime（30s）：客户端探活间隔下界，见上。
//   - MaxConcurrentStreams 32：agent 一条连接上只有一条动作流加少量 unary RPC，32 留足余量。
//   - ConnectionTimeout 15s：握手（含 TLS）超时。agent 侧拨号超时是 10s，服务端取略长的值，
//     只回收真正卡住的握手，不抢在客户端之前切断。
//
// 测试通过包级变量 serverTiming 缩短这些值；生产路径只用下面这组默认值。
type channelTiming struct {
	KeepaliveTime        time.Duration
	KeepaliveTimeout     time.Duration
	KeepaliveMinTime     time.Duration
	MaxConcurrentStreams uint32
	ConnectionTimeout    time.Duration
}

// serverTiming 是生产取值。
var serverTiming = channelTiming{
	KeepaliveTime:        60 * time.Second,
	KeepaliveTimeout:     20 * time.Second,
	KeepaliveMinTime:     AgentKeepaliveMinTime,
	MaxConcurrentStreams: 32,
	ConnectionTimeout:    15 * time.Second,
}

// GRPCServer 构造（并缓存）节点侧的 gRPC 服务端：mTLS + 准入拦截器 + 六个 RPC。
func (s *Server) GRPCServer() (*grpc.Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.grpcSrv != nil {
		return s.grpcSrv, nil
	}
	tlsCfg, err := s.TLSConfig()
	if err != nil {
		return nil, err
	}
	tm := serverTiming
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.ChainUnaryInterceptor(s.admitUnary),
		grpc.ChainStreamInterceptor(s.admitStream),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: tm.KeepaliveTime, Timeout: tm.KeepaliveTimeout}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: tm.KeepaliveMinTime, PermitWithoutStream: true}),
		grpc.MaxConcurrentStreams(tm.MaxConcurrentStreams),
		grpc.ConnectionTimeout(tm.ConnectionTimeout),
		// 消息大小上限：显式写出来，取共享常量 contract.MaxNodeMessageBytes（依据见那里的实测表）。
		// 收与发都设同一个数——两侧对称，读代码时不必分辨 "这条 RPC 是上行还是下行"。
		grpc.MaxRecvMsgSize(contract.MaxNodeMessageBytes),
		grpc.MaxSendMsgSize(contract.MaxNodeMessageBytes),
	)
	wire.RegisterNodeAgentServer(srv, s)
	s.grpcSrv = srv
	return srv, nil
}

// Serve 监听配置里的地址并开始服务。
//
// 端口合法性在 rolecfg 加载配置时就判过（区间、NodePort 段、K8s 固定端口，契约 §4）；
// 这里负责**占用**与"这个 IP 是不是本机的"这两类只有 bind 才知道的事，并把错误
// 翻成能照做的提示——hub 起不来时运维要的第一句话是"去看哪个进程/哪块网卡"。
func (s *Server) Serve(ctx context.Context) error {
	if len(s.allowed) == 0 {
		// 门禁没开这件事必须**可见**：留空是允许的（很多环境下节点网段本来就只靠证书信任），
		// 但"我们以为它开着"才是安全事故的开始。
		s.log.Warn("enrollment CIDR gate is disabled (identity.allowedCIDRs is empty): any peer holding valid credentials can enroll from any network; " +
			"if the node subnet is fixed, consider setting it: identity is still carried by machine-id; this gate only guards against cross-talk")
	} else {
		s.log.Info("enrollment CIDR gate enabled", "allowedCIDRs", s.allowedText)
	}
	addr := s.cfg.Listen.Addr()
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("%w\nhint: %s", err, listenHint(err, s.cfg.Listen))
	}
	// 打印的是**生效值**而不是配置原文：留空 = 跟随 hub 自身版本，这一层说反了会让人在
	// "hub 升完、节点还是旧版本"的现场（真机遇到过）查错方向——日志里只看到 minAgentVersion=""
	// 时，没人能判断那是"跟随自身"还是"没配"。
	minAgent, err := s.cfg.EffectiveMinAgentVersion(version.Version)
	if err != nil {
		minAgent = "(config unavailable: " + err.Error() + ")"
	}
	s.log.Info("hub listening", "addr", addr, "minAgentVersion", minAgent)
	return s.ServeListener(ctx, lis)
}

// listenHint 把 bind 失败翻成可照做的下一步。
func listenHint(err error, l rolecfg.Listen) string {
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return fmt.Sprintf("address %s is already in use: a process on this machine is already listening on it (use `lsof -nP -iTCP:%d -sTCP:LISTEN` to find out who). "+
			"if that is another hub, first confirm whether it is the one you want: two hubs competing for the same submit plane causes move to submit to one of them while believing there is only one", l.Addr(), l.Port)
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		return fmt.Sprintf("address %s does not belong to any local network interface: listen.address must be an IP **held by this machine** and reachable by nodes (contract §4 requires a literal IP, "+
			"do not write 0.0.0.0 or a hostname); first verify with `ip addr`", l.Addr())
	default:
		return "check listen.address / listen.port in nodeferry.yaml (must be a specific IP held by this machine; port defaults to 27443) and this process's permissions"
	}
}

// ServeListener 在给定监听器上服务，直到 ctx 被取消。
//
// 与 Serve 分开是因为测试要挂在 bufconn 上跑**同一条生产路径**（同一个 mTLS 配置、
// 同一组拦截器），而不是造一个"测试专用服务端"——那样测的就不是要上线的东西了。
func (s *Server) ServeListener(ctx context.Context, lis net.Listener) error {
	srv, err := s.GRPCServer()
	if err != nil {
		return err
	}
	// 调度循环与服务同生命周期。启动失败直接让 hub 起不来：enabled 的人期望调度在跑，
	// 悄悄不跑比报错更危险。
	// 派生 ctx 由本函数持有：调用方的 ctx 可能永不取消（如测试夹具的 Background），
	// 因此不能只靠它等循环退出；返回前（含 Serve 出错路径）由 defer 取消并等待。
	schedCtx, cancelSched := context.WithCancel(ctx)
	schedDone, err := s.startSchedule(schedCtx)
	if err != nil {
		cancelSched()
		return fmt.Errorf("schedule: %w", err)
	}
	defer s.stopSchedule(cancelSched, schedDone)
	defer s.startNotify(ctx)()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("hub service exited: %w", err)
		}
		return nil
	case <-ctx.Done():
		stopped := make(chan struct{})
		go func() {
			srv.GracefulStop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(gracefulStopTimeout):
			// 超时后强停：等在途动作收尾是有价值的，但不能无限等——Ctrl-C 之后
			// 一个卡住的连接不该让进程留在那里。
			srv.Stop()
			<-stopped
		}
		return nil
	}
}

// stopSchedule 取消调度循环并等它退出（done 为 nil 表示未启用，只取消）。
// 等待有上限：循环的一次评估可能卡在外部告警命令上，不能让关停无限期阻塞。
func (s *Server) stopSchedule(cancel context.CancelFunc, done <-chan struct{}) {
	cancel()
	if done != nil {
		select {
		case <-done:
		case <-time.After(gracefulStopTimeout):
			s.log.Warn("schedule loop did not exit within the shutdown timeout; returning anyway")
		}
	}
}

// discardLogger 是默认日志口：什么都不做。
type discardLogger struct{}

func (discardLogger) Debug(string, ...any) {}
func (discardLogger) Info(string, ...any)  {}
func (discardLogger) Warn(string, ...any)  {}
func (discardLogger) Error(string, ...any) {}
