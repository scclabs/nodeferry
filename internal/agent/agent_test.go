package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/backoff"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// TestHelloRejectedStopsRun 验证准入被拒时 Run 立刻返回，且错误里带着 hub 给的原因与最低版本。
//
// 为什么这条必须"返回错误"而不是退避重连：拒绝是 hub 的判断，不是网络问题——
// 同一台机器用同样的二进制重试一万次也还是同一句拒绝。让它退避重连只会把
// "该升级了"变成一条一直在滚的日志。
func TestHelloRejectedStopsRun(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)
	env.hub.setAcceptHello(false)

	_, _, done := startAgent(t, env.defaults())

	err := waitRun(t, done)
	if err == nil {
		t.Fatal("Hello 被拒时 Run 应当返回错误，实际返回 nil")
	}
	// 必须是**可判定**的拒绝类型：Run 靠它把"被拒"与"连不上"分开（前者不重试）。
	var rejected *HelloRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("错误应当是 *HelloRejectedError（Run 据此判定不再重试），实际 %T: %v", err, err)
	}
	if rejected.Reason != "machine-id 不在预登记名单内" || rejected.MinSupportedBinaryVersion != "9.9.9" {
		t.Fatalf("错误里应当带上 hub 给的原因与最低版本，实际 %+v", rejected)
	}
	for _, want := range []string{
		"machine-id 不在预登记名单内", // hub 给的原因必须原样带出来（节点日志要能照抄）
		"9.9.9",               // min_supported_binary_version 必须在错误里
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误里缺少 %q：%v", want, err)
		}
	}

	hellos, _, _, _, reports := env.hub.counters()
	if hellos != 1 {
		t.Fatalf("Hello 应当只被调用 1 次（拒绝后不再重试），实际 %d 次", hellos)
	}
	if reports != 0 {
		t.Fatalf("被拒之后不应再上报进度，实际上报 %d 次", reports)
	}
}

// TestHelloCarriesMachineIDAndProtocol 验证连接首帧的内容（契约 §3.1）：
// machine-id 是本机值，协议 major/minor 来自 version 包。
func TestHelloCarriesMachineIDAndProtocol(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	_, cancel, done := startAgent(t, env.defaults())
	env.hub.waitStream(t) // 动作流建立 = Hello 已经通过 + ReportState 已发完
	cancel()
	_ = waitRun(t, done)

	env.hub.mu.Lock()
	got := append([]string(nil), env.hub.machineIDs...)
	env.hub.mu.Unlock()
	if len(got) == 0 || got[0] != testMachine {
		t.Fatalf("Hello 应该携带本机 machine-id %s，实际 %v", testMachine, got)
	}
}

// TestEnrollWritesCertKeyAndCA 验证首次入网的落盘结果（契约 §2.2）。
//
// 断言写死期望值：证书必须落在 pki.agent.crt、私钥 0600、CA 落在 trustAnchor.caCert，
// 且落盘后的证书能被 agent 自己认成"已入网"。
func TestEnrollWritesCertKeyAndCA(t *testing.T) {
	env := newTestEnv(t, nil)
	tokenPath := env.writeTokenFile(t, env.hub.ca.CertPEM, "", "")

	opts := env.defaults()
	_, cancel, done := startAgent(t, opts)
	env.hub.waitStream(t)
	cancel()
	_ = waitRun(t, done)

	_, _, enrolls, _, _ := env.hub.counters()
	if enrolls != 1 {
		t.Fatalf("首次入网应当只调一次 Enroll，实际 %d 次", enrolls)
	}

	certPath := filepath.Join(env.root, "pki", "agent.crt")
	keyPath := filepath.Join(env.root, "pki", "agent.key")
	caPath := filepath.Join(env.root, "pki", "hub-ca.crt")

	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatalf("读落盘证书 %s 失败: %v", certPath, err)
	}
	if got, err := identity.MachineIDFromCertPEM(certPEM); err != nil || got != testMachine {
		t.Fatalf("落盘证书的身份应当是 %s，实际 %q（err=%v）", testMachine, got, err)
	}

	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("读落盘私钥 %s 失败: %v", keyPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("私钥权限必须是 0600，实际 %#o", perm)
	}

	caOnDisk, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatalf("读落盘 CA %s 失败: %v", caPath, err)
	}
	// 写下去的必须是 token 里那张 CA（逐字节比较：指纹相等是必要不充分条件，
	// 而这里要断言的正是"原样落盘"）。
	if string(caOnDisk) != string(env.hub.ca.CertPEM) {
		t.Fatal("落盘的信任锚与 token 文件里的 CA 内容不一致")
	}

	// 入网完成后同一份配置应当被判成"已入网"。
	inspection := inspectIdentity(opts.Config, testMachine)
	if !inspection.Enrolled {
		t.Fatal("入网落盘之后本地身份应当可用，实际仍被判为未入网")
	}
	_ = tokenPath
}

// TestEnrollRejectsMismatchedCAFingerprint 验证入网响应里的 CA 指纹与信任锚不一致时**必须失败**。
//
// 这是整个信任锚机制的支点：如果这里放行，一次被接管的入网就会把攻击者的 CA
// 写进 trustAnchor.caCert，从此这台机器把冒充者当 hub。断言同时要求"磁盘上什么都没多写"。
func TestEnrollRejectsMismatchedCAFingerprint(t *testing.T) {
	env := newTestEnv(t, nil)
	// token 里给一个**别的 CA** 的指纹：内容一致且形态合法（LoadTokenFile 会通过），
	// 但与 hub 实际出示的 CA 不符。
	otherCA, err := identity.NewCA("nodeferry-token-ca")
	if err != nil {
		t.Fatalf("生成另一套 CA 失败: %v", err)
	}
	otherFP, err := identity.Fingerprint(otherCA.CertPEM)
	if err != nil {
		t.Fatalf("计算指纹失败: %v", err)
	}
	env.writeTokenFile(t, env.hub.ca.CertPEM, otherFP, "")

	_, _, done := startAgent(t, env.defaults())

	gerr := waitRun(t, done)
	if gerr == nil {
		t.Fatal("信任锚指纹不符时 Run 必须失败，实际返回 nil")
	}
	// 这条路径的失败点在**读 token 文件**时：文件里 caFingerprint 与 caCert 都对不上，
	// LoadTokenFile 会在建立任何连接之前就拒绝（更早、更省事）。
	// 入网响应与信任锚不一致的那道校验由 TestEnrollAlreadyEnrolledRejectsForeignCA 兼住。
	if !strings.Contains(gerr.Error(), "caFingerprint 与 caCert 不一致") {
		t.Fatalf("错误里应当指出 token 文件的指纹与证书不一致：%v", gerr)
	}

	for _, p := range []string{
		filepath.Join(env.root, "pki", "agent.crt"),
		filepath.Join(env.root, "pki", "agent.key"),
		filepath.Join(env.root, "pki", "hub-ca.crt"),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("指纹不符时 %s 不该被写出来", p)
		}
	}
}

// TestEnrollAlreadyEnrolledUsesCertificate 验证 already_enrolled == true 不是失败（契约 §2.2 第 4 条）：
// 响应里的证书照常落盘，agent 继续接入。
//
// 这里刻意让 hub 在 already_enrolled 时回一张**另一套 CA** 的证书：契约要求 agent 校验
// 响应里的 CA 就是信任锚，因此这条用例同时钉住"already_enrolled 不是'什么都信'的借口"。
func TestEnrollAlreadyEnrolledRejectsForeignCA(t *testing.T) {
	env := newTestEnv(t, nil)
	env.writeTokenFile(t, env.hub.ca.CertPEM, "", "")
	env.hub.setAlreadyEnrolledForeignCA(true)

	_, _, done := startAgent(t, env.defaults())
	gerr := waitRun(t, done)
	if gerr == nil {
		t.Fatal("already_enrolled 响应里带的是另一套 CA，Run 必须失败")
	}
	if !strings.Contains(gerr.Error(), "refusing to write any credential") {
		t.Fatalf("错误里应当说明拒绝落盘凭据：%v", gerr)
	}
}

// TestEnrollAlreadyEnrolledIsNotFailure 验证 already_enrolled == true **不是失败**（契约 §2.2 第 4 条）：
// 它是"这台机器上次已经领过证书了"的正常回放，agent 应当照常落盘并接入。
//
// 这条与上一条是一对：上一条说明"回放不等于什么都信"，这一条说明"回放不等于出错"。
// 少了这一条，实现里一个"看到 already_enrolled 就 return error"的写法不会被任何用例拦住。
func TestEnrollAlreadyEnrolledIsNotFailure(t *testing.T) {
	env := newTestEnv(t, nil)
	env.writeTokenFile(t, env.hub.ca.CertPEM, "", "")
	env.hub.setAlreadyEnrolled(true)

	_, cancel, done := startAgent(t, env.defaults())
	env.hub.waitStream(t) // 会话建立 = 入网被认为成功、hello 通过
	cancel()
	// 取消之后 Run 返回 context.Canceled 是正常的收尾；关键是它不是因为 already_enrolled 而失败。
	if err := waitRun(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("already_enrolled 不是失败，取消后 Run 应当只返回 context.Canceled，实际 %v", err)
	}

	_, _, enrolls, _, _ := env.hub.counters()
	if enrolls != 1 {
		t.Fatalf("应当只调一次 Enroll，实际 %d 次", enrolls)
	}
	// 证书必须真的落盘了（回放回来的证书也算数，否则每次启动都会再入网一次）。
	certPEM, err := os.ReadFile(filepath.Join(env.root, "pki", "agent.crt"))
	if err != nil {
		t.Fatalf("already_enrolled 的响应也必须落盘: %v", err)
	}
	if got, err := identity.MachineIDFromCertPEM(certPEM); err != nil || got != testMachine {
		t.Fatalf("落盘证书的身份应当是 %s，实际 %q（err=%v）", testMachine, got, err)
	}
}

// TestNewRejectsHeartbeatOutOfRange 验证心跳间隔按 rolecfg 的边界校验（契约 §3.2）。
//
// 为什么在构造期就拦：心跳 × 3 就是"节点离线多久才被发现"，
// 一个 0 或者一个 1ms 的心跳会把节点日志与 hub 都淹掉，而这类配置错误没有任何运行时症状。
func TestNewRejectsHeartbeatOutOfRange(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second, 500 * time.Millisecond, rolecfg.MaxHeartbeat + time.Second} {
		opts := Options{
			Config:    rolecfg.Agent{Hub: testHubAddr, Heartbeat: rolecfg.Duration(d)},
			MachineID: testMachine,
			StateDir:  t.TempDir(),
		}
		if _, err := New(opts); err == nil {
			t.Fatalf("心跳 %s 越界时 New 应当报错", d)
		}
	}
	for _, d := range []time.Duration{rolecfg.MinHeartbeat, rolecfg.DefaultHeartbeat, rolecfg.MaxHeartbeat} {
		opts := Options{
			Config:    rolecfg.Agent{Hub: testHubAddr, Heartbeat: rolecfg.Duration(d)},
			MachineID: testMachine,
			StateDir:  t.TempDir(),
		}
		if _, err := New(opts); err != nil {
			t.Fatalf("心跳 %s 在允许范围内，New 不该报错: %v", d, err)
		}
	}
}

// TestSessionAfterEnrollRunsOnVerifiedMTLS 是定稿要求 A 与"入网成功后重拨"的合体用例。
//
// 它断言三件事，三件都在同一台假 hub 上可观测：
//  1. 入网首跳**不带客户端证书**（hub 侧看到的客户端证书张数是 0）；
//  2. 入网成功后 agent **重新拨号**，这条新连接的身份是 hub 签发、服务端**验过链**的证书
//     （VerifiedChains 非空）——即会话真的跑在 mTLS 上，而不是复用那条"身份未经校验"的首跳；
//  3. 次序是 enroll → hello（先拿身份，再开会话）。
//
// 第 2 条是这条用例的核心：如果实现改成"入网后原地复用首跳连接"，第 1 条仍然成立、
// 但 helloVerifiedIDs 会取不到值（首跳没有客户端证书），用例立刻红。
func TestSessionAfterEnrollRunsOnVerifiedMTLS(t *testing.T) {
	env := newTestEnv(t, nil)
	env.writeTokenFile(t, env.hub.ca.CertPEM, "", "")

	_, cancel, done := startAgent(t, env.defaults())
	defer func() { cancel(); _ = waitRun(t, done) }()
	env.hub.waitStream(t)

	if got := env.hub.enrollPeerCertCounts(); len(got) != 1 || got[0] != 0 {
		t.Fatalf("入网首跳不该带客户端证书，实际每次 Enroll 的证书张数 %v", got)
	}
	if got := env.hub.helloVerifiedIDsSnapshot(); len(got) == 0 || got[0] != testMachine {
		t.Fatalf("入网之后的会话必须是**链已校验**的 mTLS（身份 %s），实际 %v", testMachine, got)
	}
	if got := env.hub.eventLog(); len(got) != 2 || got[0] != "enroll" || got[1] != "hello" {
		t.Fatalf("次序应当是先入网再上好身份的会话（enroll → hello），实际 %v", got)
	}
}

// TestRenewOnSeventyPercent 验证契约 §2.3 的 70% 续期触发。
//
// 用一张"已用掉 95% 有效期"的本地证书启动：agent 应当在会话建立后自动续期，
// 并把新证书落盘（新证书的 NotAfter 比旧证书晚）。
func TestRenewOnSeventyPercent(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	oldCert := env.writeEnrolledCert(t, 0.95)

	_, cancel, done := startAgent(t, env.defaults())
	env.hub.waitStream(t)

	// 等续期真的发生（按事件轮询，不 sleep 固定时长）。
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, _, _, renews, _ := env.hub.counters()
		if renews > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("10s 内 agent 没有触发续期（证书已用到 95%）")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// 续期成功后证书会被替换：新证书的 NotAfter 必须晚于旧证书。
	newPEM, err := os.ReadFile(filepath.Join(env.root, "pki", "agent.crt"))
	if err != nil {
		t.Fatalf("读续期后的证书失败: %v", err)
	}
	newCert, err := identity.ParseCertPEM(newPEM)
	if err != nil {
		t.Fatalf("解析续期后的证书失败: %v", err)
	}
	if !newCert.NotAfter.After(oldCert.NotAfter) {
		t.Fatalf("续期后证书的 NotAfter 应当更晚：旧 %s，新 %s", oldCert.NotAfter, newCert.NotAfter)
	}
	cancel()
	_ = waitRun(t, done)
}

// TestNoRenewWhenFresh 验证"刚签发的证书不会触发续期"——否则每次启动都会换证书，
// hub 侧的签发日志会变成噪声，且换证书意味着一次不必要的重连。
func TestNoRenewWhenFresh(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	_, cancel, done := startAgent(t, env.defaults())
	env.hub.waitStream(t)
	cancel()
	_ = waitRun(t, done)

	if _, _, _, renews, _ := env.hub.counters(); renews != 0 {
		t.Fatalf("刚签发的证书不该触发续期，实际续期 %d 次", renews)
	}
}

// TestOnSessionReadyFiresOncePerSession 验证「会话就绪」这个信号每条会话恰好一次。
//
// 它是 `agent run --once` 的判据（自检完成就退出）：少一次会让 --once 永远不返回，
// 多一次或跨会话粘连都会让"一次自检"变成"一次说不清的等待"。断开重连后必须再来一次，
// 否则 --once 在"第一次连接失败、第二次成功"这种常见情形下会挂住。
func TestOnSessionReadyFiresOncePerSession(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	opts := env.defaults()
	ready := make(chan struct{}, 4)
	opts.OnSessionReady = func() { ready <- struct{}{} }

	_, cancel, done := startAgent(t, opts)
	defer func() { cancel(); _ = waitRun(t, done) }()
	env.hub.waitStream(t)

	waitSignal(t, ready, "第一次会话就绪")
	env.hub.dropStream(t)
	waitSignal(t, ready, "重连后的第二次会话就绪")
}

// waitSignal 等一个就绪信号（带超时）。
func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("10s 内没有等到%s", what)
	}
}

// TestHeartbeatInterval 验证心跳按 cfg.Heartbeat 的节奏发生（契约 §3.2）。
//
// 用小间隔 + 事件计数：等的是"心跳次数到了 3"，不是"睡够了多久"。
func TestHeartbeatInterval(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	opts := env.defaults()
	// New 会按 rolecfg 的边界校验心跳（1s-5min，契约 §3.2），因此这里取允许的最小值 1s：
	// 用例等的是"心跳次数到 3"这个事件，不是"睡够多久"。
	opts.Config.Heartbeat = rolecfg.Duration(time.Second)
	_, cancel, done := startAgent(t, opts)
	env.hub.waitStream(t)

	deadline := time.Now().Add(8 * time.Second)
	for {
		_, beats, _, _, _ := env.hub.counters()
		if beats >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("8s 内心跳不到 3 次，实际 %d 次", beats)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	_ = waitRun(t, done)
}

// TestRunKeepsRetryingWhenDialTimesOut 锁住"拨号超时属于可重试的断连"。
//
// 现场来由（2026-11-14 真机验收）：hub 停掉之后 agent **没有重连**，而是十几秒后静默退出
// （systemd 记到的结果是 `Deactivated successfully`、退出码 0），日志最后一句却还写着
// "与 hub 的连接中断，将退避重连"。根因在 Run 的 switch：`context.DeadlineExceeded` 与
// "父 ctx 已取消"原本写在同一格里、并 `return ctx.Err()`——拨号 10s 超时命中它时父 ctx
// 还活着，Run 于是返回 **nil**，被上层当成正常收尾。
//
// 这条用例不碰网络：注入的 Dial 直接返回与 dial.Dial 超时同形的错误（包着
// context.DeadlineExceeded）。判据是"它必须拨第二次"——超时之后还在重连，而不是退出。
func TestRunKeepsRetryingWhenDialTimesOut(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	opts := env.defaults()
	var dials atomic.Int32
	opts.Dial = func(_ context.Context, cfg dialConfig) (Pipe, error) {
		dials.Add(1)
		return nil, fmt.Errorf("连接 hub %s 超时/失败（10s 内未就绪）: %w", cfg.Hub, context.DeadlineExceeded)
	}
	// 退避钉到毫秒级：这条用例要问的是"会不会重连"，不是"等了多久"。
	opts.Backoff = backoff.Config{Base: time.Millisecond, Max: 2 * time.Millisecond, Factor: 2, Jitter: 0}

	_, cancel, done := startAgent(t, opts)
	deadline := time.Now().Add(5 * time.Second)
	for dials.Load() < 2 && time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("拨号超时之后 Run 直接返回了（err=%v）：它必须退避重连。"+
				"真机上这一条的表现就是「hub 一挂，agent 静默退出」", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if got := dials.Load(); got < 2 {
		t.Fatalf("5s 内只拨了 %d 次：拨号超时被当成了收尾，没有重连", got)
	}
	cancel()
	if err := waitRun(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消之后 Run 应当只返回 context.Canceled，实际 %v", err)
	}
}
