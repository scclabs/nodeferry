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
	"github.com/scclabs/nodeferry/internal/contract"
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
		t.Fatal("Run should return an error when Hello is rejected, got nil")
	}
	// 必须是**可判定**的拒绝类型：Run 靠它把"被拒"与"连不上"分开（前者不重试）。
	var rejected *HelloRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("error should be *HelloRejectedError (Run uses it to stop retrying), got %T: %v", err, err)
	}
	if rejected.Reason != "machine-id is not on the pre-registered list" || rejected.MinSupportedBinaryVersion != "9.9.9" {
		t.Fatalf("error should carry the hub-provided reason and minimum version, got %+v", rejected)
	}
	for _, want := range []string{
		"machine-id is not on the pre-registered list", // the hub-provided reason must be carried through verbatim (node logs must be copyable)
		"9.9.9", // min_supported_binary_version must be in the error
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error is missing %q: %v", want, err)
		}
	}

	hellos, _, _, _, reports := env.hub.counters()
	if hellos != 1 {
		t.Fatalf("Hello should be called once (no retry after rejection), got %d", hellos)
	}
	if reports != 0 {
		t.Fatalf("no progress should be reported after rejection, got %d reports", reports)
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
		t.Fatalf("Hello should carry the local machine-id %s, got %v", testMachine, got)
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
		t.Fatalf("first enrollment should call Enroll exactly once, got %d", enrolls)
	}

	certPath := filepath.Join(env.root, "pki", "agent.crt")
	keyPath := filepath.Join(env.root, "pki", "agent.key")
	caPath := filepath.Join(env.root, "pki", "hub-ca.crt")

	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatalf("read persisted certificate %s: %v", certPath, err)
	}
	if got, err := identity.MachineIDFromCertPEM(certPEM); err != nil || got != testMachine {
		t.Fatalf("persisted certificate identity should be %s, got %q (err=%v)", testMachine, got, err)
	}

	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("read persisted private key %s: %v", keyPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("private key permissions must be 0600, got %#o", perm)
	}

	caOnDisk, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatalf("read persisted CA %s: %v", caPath, err)
	}
	// 写下去的必须是 token 里那张 CA（逐字节比较：指纹相等是必要不充分条件，
	// 而这里要断言的正是"原样落盘"）。
	if string(caOnDisk) != string(env.hub.ca.CertPEM) {
		t.Fatal("persisted trust anchor does not match the CA in the token file")
	}

	// 入网完成后同一份配置应当被判成"已入网"。
	inspection := inspectIdentity(opts.Config, testMachine)
	if !inspection.Enrolled {
		t.Fatal("local identity should be usable after enrollment is persisted, but it is still judged not enrolled")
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
		t.Fatalf("generate another CA: %v", err)
	}
	otherFP, err := identity.Fingerprint(otherCA.CertPEM)
	if err != nil {
		t.Fatalf("compute fingerprint: %v", err)
	}
	env.writeTokenFile(t, env.hub.ca.CertPEM, otherFP, "")

	_, _, done := startAgent(t, env.defaults())

	gerr := waitRun(t, done)
	if gerr == nil {
		t.Fatal("Run must fail when the trust anchor fingerprint mismatches, got nil")
	}
	// 这条路径的失败点在**读 token 文件**时：文件里 caFingerprint 与 caCert 都对不上，
	// LoadTokenFile 会在建立任何连接之前就拒绝（更早、更省事）。
	// 入网响应与信任锚不一致的那道校验由 TestEnrollAlreadyEnrolledRejectsForeignCA 兼住。
	if !strings.Contains(gerr.Error(), "does not match caCert") {
		t.Fatalf("error should point out that the token file fingerprint does not match the certificate: %v", gerr)
	}

	for _, p := range []string{
		filepath.Join(env.root, "pki", "agent.crt"),
		filepath.Join(env.root, "pki", "agent.key"),
		filepath.Join(env.root, "pki", "hub-ca.crt"),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s must not be written when the fingerprint mismatches", p)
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
		t.Fatal("already_enrolled response carries a different CA; Run must fail")
	}
	if !strings.Contains(gerr.Error(), "refusing to write any credential") {
		t.Fatalf("error should say the credentials were rejected and not persisted: %v", gerr)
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
		t.Fatalf("already_enrolled is not a failure; after cancel Run should return only context.Canceled, got %v", err)
	}

	_, _, enrolls, _, _ := env.hub.counters()
	if enrolls != 1 {
		t.Fatalf("Enroll should be called once, got %d", enrolls)
	}
	// 证书必须真的落盘了（回放回来的证书也算数，否则每次启动都会再入网一次）。
	certPEM, err := os.ReadFile(filepath.Join(env.root, "pki", "agent.crt"))
	if err != nil {
		t.Fatalf("the already_enrolled response must also be persisted: %v", err)
	}
	if got, err := identity.MachineIDFromCertPEM(certPEM); err != nil || got != testMachine {
		t.Fatalf("persisted certificate identity should be %s, got %q (err=%v)", testMachine, got, err)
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
			t.Fatalf("New should fail for out-of-range heartbeat %s", d)
		}
	}
	for _, d := range []time.Duration{rolecfg.MinHeartbeat, rolecfg.DefaultHeartbeat, rolecfg.MaxHeartbeat} {
		opts := Options{
			Config:    rolecfg.Agent{Hub: testHubAddr, Heartbeat: rolecfg.Duration(d)},
			MachineID: testMachine,
			StateDir:  t.TempDir(),
		}
		if _, err := New(opts); err != nil {
			t.Fatalf("heartbeat %s is within range; New should not fail: %v", d, err)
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
		t.Fatalf("the first enrollment hop must not carry a client certificate; certificate counts per Enroll: %v", got)
	}
	if got := env.hub.helloVerifiedIDsSnapshot(); len(got) == 0 || got[0] != testMachine {
		t.Fatalf("the session after enrollment must be mTLS with a verified chain (identity %s), got %v", testMachine, got)
	}
	if got := env.hub.eventLog(); len(got) != 2 || got[0] != "enroll" || got[1] != "hello" {
		t.Fatalf("order should be enroll first, then the session with identity (enroll → hello), got %v", got)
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
			t.Fatal("agent did not trigger renewal within 10s (certificate is at 95% of its lifetime)")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// 续期成功后证书会被替换：新证书的 NotAfter 必须晚于旧证书。
	newPEM, err := os.ReadFile(filepath.Join(env.root, "pki", "agent.crt"))
	if err != nil {
		t.Fatalf("read renewed certificate: %v", err)
	}
	newCert, err := identity.ParseCertPEM(newPEM)
	if err != nil {
		t.Fatalf("parse renewed certificate: %v", err)
	}
	if !newCert.NotAfter.After(oldCert.NotAfter) {
		t.Fatalf("renewed certificate NotAfter should be later: old %s, new %s", oldCert.NotAfter, newCert.NotAfter)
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
		t.Fatalf("a freshly issued certificate must not trigger renewal, got %d renewals", renews)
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

	waitSignal(t, ready, "first session ready")
	env.hub.dropStream(t)
	waitSignal(t, ready, "second session ready after reconnect")
}

// waitSignal 等一个就绪信号（带超时）。
func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s within 10s", what)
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
			t.Fatalf("fewer than 3 heartbeats within 8s, got %d", beats)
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
		return nil, fmt.Errorf("connect to hub %s timed out or failed (not ready within 10s): %w", cfg.Hub, context.DeadlineExceeded)
	}
	// 退避钉到毫秒级：这条用例要问的是"会不会重连"，不是"等了多久"。
	opts.Backoff = backoff.Config{Base: time.Millisecond, Max: 2 * time.Millisecond, Factor: 2, Jitter: 0}

	_, cancel, done := startAgent(t, opts)
	deadline := time.Now().Add(5 * time.Second)
	for dials.Load() < 2 && time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("Run returned right after a dial timeout (err=%v): it must back off and reconnect. "+
				"on real hardware this shows up as \"hub goes down, agent silently exits\"", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if got := dials.Load(); got < 2 {
		t.Fatalf("only %d dial attempts within 5s: a dial timeout was treated as shutdown, with no reconnect", got)
	}
	cancel()
	if err := waitRun(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("after cancel Run should return only context.Canceled, got %v", err)
	}
}

// TestRenewLoopSurvivesSlowFirstDial 验证缺陷 A：首次拨号慢于一个心跳周期（或首次拨号失败
// 处于退避重连期间）时，renewLoop 遇到 pipe == nil 不会提前退出，连上后证书进入 >70% 寿命
// 仍会自动触发 Renew 换证；会话退出后 pipe 引用也会被清空。
func TestRenewLoopSurvivesSlowFirstDial(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	// 已用 50% 寿命：刚连上时不触发续期，后续通过 opts.Now 推进 30% 后进入 80%（>70%）。
	oldCert := env.writeEnrolledCert(t, 0.50)

	opts := env.defaults()
	opts.Config.Heartbeat = rolecfg.Duration(time.Second)

	var nowUnix atomic.Int64
	nowUnix.Store(time.Now().Unix())
	opts.Now = func() time.Time { return time.Unix(nowUnix.Load(), 0) }

	var dialAttempts atomic.Int32
	opts.Dial = func(ctx context.Context, cfg dialConfig) (Pipe, error) {
		if dialAttempts.Add(1) == 1 {
			// 首次拨号耗时超过 1 个心跳周期，保证 renewLoop 至少 tick 一次并看到 pipe == nil。
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(1300 * time.Millisecond):
				return nil, errors.New("simulated slow initial dial failure")
			}
		}
		return env.hub.dial(ctx, cfg)
	}

	ag, cancel, done := startAgent(t, opts)
	env.hub.waitStream(t)

	if got := dialAttempts.Load(); got < 2 {
		t.Fatalf("expected at least 2 dial attempts after slow first dial failure, got %d", got)
	}
	if _, _, _, renews, _ := env.hub.counters(); renews != 0 {
		t.Fatalf("certificate at 50%% lifetime should not renew on initial connect, got %d renews", renews)
	}

	// 推进时钟 30% 寿命：旧证书到达 ~80%（>70%），只能由仍存活的 renewLoop 触发换证。
	nowUnix.Store(time.Now().Add(testLeafYear * 30 / 100).Unix())

	waitFor(t, 5*time.Second, "renewLoop to trigger Renew after slow start", func() bool {
		_, _, _, renews, _ := env.hub.counters()
		return renews >= 1
	})
	waitFor(t, 5*time.Second, "agent to reconnect with renewed certificate", func() bool {
		hellos, _, _, _, _ := env.hub.counters()
		return hellos >= 2
	})

	newPEM, err := os.ReadFile(filepath.Join(env.root, "pki", "agent.crt"))
	if err != nil {
		t.Fatalf("read renewed certificate: %v", err)
	}
	newCert, err := identity.ParseCertPEM(newPEM)
	if err != nil {
		t.Fatalf("parse renewed certificate: %v", err)
	}
	if !newCert.NotAfter.After(oldCert.NotAfter) {
		t.Fatalf("renewed certificate NotAfter should be later: old %s, new %s", oldCert.NotAfter, newCert.NotAfter)
	}

	cancel()
	_ = waitRun(t, done)
	if ag.pipeSnapshot() != nil {
		t.Fatal("pipe should be cleared after runSession exits")
	}
}

// TestRenewDeferredWhileActionInFlight 验证缺陷 B：在途动作执行期间即使证书超过 70% 寿命
// 并经过至少一个心跳 tick，renewLoop 也会暂缓续期与 invalidate，不打断当前动作及其回执；
// 动作完成后随后的 tick 正常完成 Renew 并重连。
func TestRenewDeferredWhileActionInFlight(t *testing.T) {
	actionStarted := make(chan struct{})
	releaseAction := make(chan struct{})

	env := newTestEnv(t, map[contract.Action]ActionFunc{
		contract.ActionPrep: func(ctx context.Context, _ any) (any, error) {
			close(actionStarted)
			select {
			case <-releaseAction:
				return contract.PrepResult{Applied: []string{"runtime"}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	env.trustHubCA(t)
	oldCert := env.writeEnrolledCert(t, 0.50)

	opts := env.defaults()
	opts.Config.Heartbeat = rolecfg.Duration(time.Second)

	var nowUnix atomic.Int64
	nowUnix.Store(time.Now().Unix())
	opts.Now = func() time.Time { return time.Unix(nowUnix.Load(), 0) }

	ag, cancel, done := startAgent(t, opts)
	defer func() { cancel(); _ = waitRun(t, done) }()
	env.hub.waitStream(t)

	env.hub.sendActionFrame(t, "prep-in-flight", contract.ActionPrep, contract.PrepArgs{})
	waitSignal(t, actionStarted, "prep action started")

	if !ag.dispatcher.Busy() || ag.dispatcher.InFlight() != 1 {
		t.Fatalf("dispatcher should report busy with 1 in-flight action, got busy=%v inFlight=%d",
			ag.dispatcher.Busy(), ag.dispatcher.InFlight())
	}

	_, beatsBefore, _, _, _ := env.hub.counters()
	// 动作阻塞期间推进时钟，使证书进入 ~80%（>70%）寿命。
	nowUnix.Store(time.Now().Add(testLeafYear * 30 / 100).Unix())

	// 等待至少 2 个心跳周期，确保 renewLoop 至少触发过 1 轮完整 tick。
	waitFor(t, 5*time.Second, "at least two heartbeats while action is in flight", func() bool {
		_, beats, _, _, _ := env.hub.counters()
		return beats >= beatsBefore+2
	})

	if hellos, _, _, renews, _ := env.hub.counters(); renews != 0 || hellos != 1 {
		t.Fatalf("renewal must be deferred while action is in flight: got hellos=%d renews=%d", hellos, renews)
	}

	// 放行动作：必须在同一条未中断的流上收到成功回执。
	close(releaseAction)
	receipt := env.hub.waitReceipt(t, "prep-in-flight")
	if receipt.GetError() != "" {
		t.Fatalf("in-flight action should succeed without interruption, got error: %s", receipt.GetError())
	}

	// 动作完成后，下一轮 tick 应当正常触发 Renew 并重连换新证。
	waitFor(t, 5*time.Second, "renewLoop to renew after in-flight action completes", func() bool {
		hellos, _, _, renews, _ := env.hub.counters()
		return renews >= 1 && hellos >= 2
	})

	newPEM, err := os.ReadFile(filepath.Join(env.root, "pki", "agent.crt"))
	if err != nil {
		t.Fatalf("read renewed certificate: %v", err)
	}
	newCert, err := identity.ParseCertPEM(newPEM)
	if err != nil {
		t.Fatalf("parse renewed certificate: %v", err)
	}
	if !newCert.NotAfter.After(oldCert.NotAfter) {
		t.Fatalf("renewed certificate NotAfter should be later: old %s, new %s", oldCert.NotAfter, newCert.NotAfter)
	}
}
