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

	"github.com/scclabs/nodeferry/internal/gate"
	"github.com/scclabs/nodeferry/internal/identity"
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

	// allowed / allowedText 是解析好的入网网段门禁（空 = 门禁未开，启动时 Warn 一次）。
	allowed     []*net.IPNet
	allowedText string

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
	// clusters 是集群客户端缓存（就绪核对读源集群 Node、切片2 装配参数要用）。
	clusters *clusterCache
	// sourceNodes 是"按集群名取读节点能力"的接缝：生产路径是缓存里的 cluster.Client，
	// 测试可以替掉它（集群 API 没法在单测里真起来，而判据必须能测）。
	sourceNodes func(cluster string) (nodeReader, error)
	// tokenWriter 是"按集群名取签发/删除引导 token 能力"的接缝（同上：集群 API 在单测里
	// 起不来，而"凭据怎么装进参数里"必须能测——它是窗口里唯一一份真凭据）。
	tokenWriter func(cluster string) (clusterTokenWriter, error)
	// nodePruner 是"按集群名取读/删 Node 对象能力"的接缝（同上：集群 API 在单测里起不来，
	// 而"删哪个对象、什么时候删、什么情况下**不**删"必须能测——这是 hub 唯一一处主动
	// 改动集群侧状态的地方）。
	nodePruner func(cluster string) (nodePruneClient, error)
	// runtimeFetch 是"按集群名现取运行时配置（只读 Pod）"的接缝（同上）。
	runtimeFetch runtimeFetchFunc
	// gateFails 是门禁判据的接缝（同上；生产路径 = gate.Fails）。
	gateFails gateFailsFunc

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
		return nil, errors.New("hub 配置里没有任何集群：迁移必须知道\"从哪来、到哪去\"，" +
			"先跑 `nodeferry config init <kubeconfig>` 把集群登记进来（契约 contract-identity-protocol.md §5）")
	}
	reg, err := registry.New(cfg.Clusters)
	if err != nil {
		return nil, err
	}
	ca, err := identity.LoadCA(cfg.PKI.CACert, cfg.PKI.CAKey)
	if err != nil {
		return nil, fmt.Errorf("加载 hub CA 失败（先跑 `nodeferry ca init`）: %w", err)
	}
	caPEM, err := os.ReadFile(cfg.PKI.CACert)
	if err != nil {
		return nil, fmt.Errorf("读 hub CA 证书 %s 失败: %w", cfg.PKI.CACert, err)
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
		prepSem:     newSemaphore(cfg.Limits.PrepConcurrency),
		clusters:    newClusterCache(),
		submitPath:  strings.TrimSpace(opts.SubmitSocketPath),
		allowed:     allowed,
		allowedText: strings.Join(allowedText, ", "),
		log:         opts.Log,
		now:         opts.Now,
		startedAt:   opts.Now(),
	}
	srv.sourceNodes = srv.cachedSourceNodes
	srv.tokenWriter = srv.cachedTokenWriter
	srv.nodePruner = srv.cachedNodePruner
	srv.runtimeFetch = srv.fetchRuntimeConfig
	srv.gateFails = gate.Fails
	return srv, nil
}

// Config 返回构造时用的配置（只读用途：CLI 要把"读的是哪一份"打进提示）。
func (s *Server) Config() rolecfg.Hub { return s.cfg }

// Registry 返回集群注册表。
func (s *Server) Registry() *registry.Registry { return s.reg }

// Views 返回在线视图快照（供提交面的 Status 与就绪核对）。
func (s *Server) Views() []NodeView { return s.sessions.views() }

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
func (s *Server) TLSConfig() (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(s.cfg.PKI.ServerCert, s.cfg.PKI.ServerKey)
	if err != nil {
		return nil, fmt.Errorf("加载 hub 服务端证书 %s / 私钥 %s 失败: %w（先跑 `nodeferry ca init`；两者必须成对）",
			s.cfg.PKI.ServerCert, s.cfg.PKI.ServerKey, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(s.caPEM) {
		return nil, fmt.Errorf("hub CA 证书 %s 解析不出任何证书：客户端链校验会退化成拒绝所有 agent", s.cfg.PKI.CACert)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    pool,
	}, nil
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
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.ChainUnaryInterceptor(s.admitUnary),
		grpc.ChainStreamInterceptor(s.admitStream),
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
			"若节点网段固定，建议配上它——身份仍由 machine-id 承担，这道门禁只防串台")
	} else {
		s.log.Info("enrollment CIDR gate enabled", "allowedCIDRs", s.allowedText)
	}
	addr := s.cfg.Listen.Addr()
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("%w\n排查：%s", err, listenHint(err, s.cfg.Listen))
	}
	// 打印的是**生效值**而不是配置原文：留空 = 跟随 hub 自身版本，这一层说反了会让人在
	// "hub 升完、节点还是旧版本"的现场（真机遇到过）查错方向——日志里只看到 minAgentVersion=""
	// 时，没人能判断那是"跟随自身"还是"没配"。
	minAgent, err := s.cfg.EffectiveMinAgentVersion(version.Version)
	if err != nil {
		minAgent = "（配置不可用：" + err.Error() + "）"
	}
	s.log.Info("hub listening", "addr", addr, "minAgentVersion", minAgent)
	return s.ServeListener(ctx, lis)
}

// listenHint 把 bind 失败翻成可照做的下一步。
func listenHint(err error, l rolecfg.Listen) string {
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return fmt.Sprintf("地址 %s 已被占用：这台机器上已有进程在监听它（`lsof -nP -iTCP:%d -sTCP:LISTEN` 查是谁）。"+
			"若那是另一个 hub，先确认它是不是你要的那个——两个 hub 抢同一个提交面会让 move 提交到其中一个却以为只有一个", l.Addr(), l.Port)
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		return fmt.Sprintf("地址 %s 不属于本机任何网卡：listen.address 必须是**本机持有**且节点能连到的 IP（契约 §4 要求 IP 字面量，"+
			"不写 0.0.0.0 也不写域名），先 `ip addr` 核对一遍", l.Addr())
	default:
		return "核对 nodeferry.yaml 的 listen.address / listen.port（必须是本机持有的具体 IP，端口默认 27443）以及本进程的权限"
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
	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("hub 服务退出: %w", err)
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

// discardLogger 是默认日志口：什么都不做。
type discardLogger struct{}

func (discardLogger) Debug(string, ...any) {}
func (discardLogger) Info(string, ...any)  {}
func (discardLogger) Warn(string, ...any)  {}
func (discardLogger) Error(string, ...any) {}
