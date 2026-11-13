package move

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeSSHTimeout：假 ssh 客户端的连接与命令超时，给足而不是抠紧。
//
// 这些测试验的是"命令怎么跑、结果怎么判"，不是"多久算超时"。假 ssh 是个 /bin/sh 脚本，
// 机器在 `-race` 且全包并行时会偶发地让一次正常的进程启动超过 2s，于是被判成超时——
// 那是**真实的 flaky 来源**，不是被测代码的问题。同类问题见 internal/sshx/sshx_test.go:101，
// 那里也是把超时给足（30s）来消除同一个假阳性。
const fakeSSHTimeout = 30 * time.Second

// failingSSH 生成一个总是连不上的假 ssh：用来验证"一台失败不中断整批"。
func failingSSH(t *testing.T) *sshx.Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho 'connect failed' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := sshx.New(sshx.Config{SSHPath: path, ConnectTimeout: fakeSSHTimeout, CommandTimeout: fakeSSHTimeout})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func testBatchInputs(t *testing.T) (config.Config, *registry.Registry) {
	t.Helper()
	cfg := config.Default()
	cfg.Clusters = []registry.Cluster{{
		Name: "cluster-b", ControlPlanes: []string{"192.0.2.21"},
		CAFingerprint: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}}
	reg, err := registry.New(cfg.Clusters)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, reg
}

// TestRunBatchContinuesAfterFailure：第 1 台失败（SSH 不通）不能挡住第 2 台。
// 批量失败的是"那一台"，不是整批——否则一次作业会被拆成很多次。
func TestRunBatchContinuesAfterFailure(t *testing.T) {
	cfg, reg := testBatchInputs(t)
	nodes := []string{"192.0.2.54", "192.0.2.55", "192.0.2.56"}
	items, err := RunBatch(context.Background(), Options{To: "cluster-b"}, nodes, cfg, reg, failingSSH(t), testLogger())
	if err != nil {
		t.Fatalf("逐台失败不该让整批返回错误: %v", err)
	}
	if len(items) != len(nodes) {
		t.Fatalf("三台都必须被尝试过，实际 %d", len(items))
	}
	for i, it := range items {
		if it.Node != nodes[i] {
			t.Fatalf("第 %d 项的节点 = %q，期望 %q（顺序即列表顺序）", i, it.Node, nodes[i])
		}
		if !it.Failed() {
			t.Fatalf("第 %d 项（%s）应当失败", i, it.Node)
		}
		if it.Skipped {
			t.Fatalf("第 %d 项不该被标成未执行", i)
		}
	}
}

// TestRunBatchMarksUntouchedNodesOnCancel：中断时剩下的节点必须是 Skipped——
// "没跑"与"跑失败"在不可逆作业里是完全不同的两件事，表里不能含糊。
func TestRunBatchMarksUntouchedNodesOnCancel(t *testing.T) {
	cfg, reg := testBatchInputs(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	items, err := RunBatch(ctx, Options{To: "cluster-b"}, []string{"192.0.2.54", "192.0.2.55"},
		cfg, reg, failingSSH(t), testLogger())
	if err == nil {
		t.Fatal("中断应当返回错误")
	}
	if len(items) != 2 {
		t.Fatalf("被中断的节点也要出现在结果里，实际 %d", len(items))
	}
	for _, it := range items {
		if !it.Skipped || it.Failed() {
			t.Fatalf("%s 应当是「未执行」而不是失败: %+v", it.Node, it)
		}
	}
}

// TestAcquireLockReturnsSentinelOnContention 锁定"因别人在跑而没执行"的机器判据：
//
//	调用方必须能用 errors.Is 判定，而不是去匹配错误文本——退出码 3 完全建立在这上面。
func TestAcquireLockReturnsSentinelOnContention(t *testing.T) {
	dir := t.TempDir()
	release, err := AcquireLock(dir, "192.0.2.54")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, err = AcquireLock(dir, "192.0.2.54")
	if !errors.Is(err, ErrNodeBusy) {
		t.Fatalf("节点锁争用必须能被 errors.Is(err, ErrNodeBusy) 判定，实际 %v", err)
	}
	if errors.Is(err, ErrBatchBusy) {
		t.Fatalf("节点锁争用不能被误判成批次锁争用，实际 %v", err)
	}
}

// TestAcquireFileLockSentinels 锁定批次锁的两种结果：空路径=不取锁；争用=ErrBatchBusy。
func TestAcquireFileLockSentinels(t *testing.T) {
	// 空路径是明确约定：不写 --lock 就是不取锁，不是错误。
	release, err := AcquireFileLock("")
	if err != nil {
		t.Fatalf("空路径应当表示不取锁，实际 %v", err)
	}
	release()

	path := filepath.Join(t.TempDir(), "batch.lock")
	first, err := AcquireFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first()

	if _, err := AcquireFileLock(path); !errors.Is(err, ErrBatchBusy) {
		t.Fatalf("批次锁争用必须能被 errors.Is(err, ErrBatchBusy) 判定，实际 %v", err)
	} else if errors.Is(err, ErrNodeBusy) {
		t.Fatalf("批次锁争用不能被误判成节点锁争用，实际 %v", err)
	}
}

// TestAcquireFileLockCreatesParentDir 锁定"锁文件放哪由调用方决定"：父目录不存在时自动建好。
func TestAcquireFileLockCreatesParentDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "deep", "batch.lock")
	release, err := AcquireFileLock(path)
	if err != nil {
		t.Fatalf("应当自动创建锁文件的父目录: %v", err)
	}
	defer release()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("锁文件应当存在: %v", err)
	}
}

// TestAcquireFileLockBadPathIsNotSkip 锁定两种"取不到锁"的区分：
// 路径本身不可用是**真实错误**（退 1），不是"别人在跑"（退 3）。
func TestAcquireFileLockBadPathIsNotSkip(t *testing.T) {
	dir := t.TempDir()
	_, err := AcquireFileLock(dir) // 目录不能当锁文件
	if err == nil {
		t.Fatal("把目录当锁文件应当报错")
	}
	if errors.Is(err, ErrBatchBusy) || errors.Is(err, ErrNodeBusy) {
		t.Fatalf("路径错误不能被当成「跳过」，否则会把配置问题报成锁争用: %v", err)
	}
}

// TestRunBatchBatchLockHeldSkipsWholeBatch 锁定批次锁语义：
// 拿不到批次锁时**一台都不执行**，整批报成 SkipBatchLocked，而且不是失败。
func TestRunBatchBatchLockHeldSkipsWholeBatch(t *testing.T) {
	cfg, reg := testBatchInputs(t)
	lock := filepath.Join(t.TempDir(), "batch.lock")
	release, err := AcquireFileLock(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	items, err := RunBatch(context.Background(), Options{To: "cluster-b", LockFile: lock},
		[]string{"192.0.2.54", "192.0.2.55"}, cfg, reg, failingSSH(t), testLogger())
	if err != nil {
		t.Fatalf("取不到批次锁时不该返回错误（跳过不是失败）: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("整批跳过应当只留下一条汇总项，实际 %d 条: %+v", len(items), items)
	}
	it := items[0]
	if !it.Skipped || it.SkipReason != SkipBatchLocked {
		t.Fatalf("应当标成 SkipBatchLocked，实际 %+v", it)
	}
	if it.Failed() {
		t.Fatalf("跳过不能被算成失败: %+v", it)
	}
	if !errors.Is(it.Err, ErrBatchBusy) {
		t.Fatalf("跳过项应当带上 ErrBatchBusy 供调用方判定，实际 %v", it.Err)
	}
	if !BatchSkipped(items) {
		t.Fatal("BatchSkipped 应当报告整批没执行")
	}
}

// TestBatchItemFailSemantics 锁定"跳过 ≠ 失败"的计数语义：
// 跳过不计入失败集合，因此不该把成功率与上层熔断计数带偏。
func TestBatchItemFailSemantics(t *testing.T) {
	cases := []struct {
		name string
		item BatchItem
		want bool
	}{
		{"真实失败算失败", BatchItem{Node: "a", Err: errors.New("boom")}, true},
		{"节点忙不算失败", BatchItem{Node: "a", Err: ErrNodeBusy, Skipped: true, SkipReason: SkipBusy}, false},
		{"整批被占不算失败", BatchItem{Node: "a", Err: ErrBatchBusy, Skipped: true, SkipReason: SkipBatchLocked}, false},
		{"中断不算失败", BatchItem{Node: "a", Skipped: true, SkipReason: SkipInterrupted}, false},
		{"成功不算失败", BatchItem{Node: "a", Result: &Result{}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.item.Failed(); got != c.want {
				t.Fatalf("Failed() = %v，期望 %v（%+v）", got, c.want, c.item)
			}
		})
	}
}

// TestRunBatchSkipReasonsAreDistinct 锁定三种"没执行"必须可区分：
// 合并成一种会让告警、成功率分母与熔断计数同时出错。
func TestRunBatchSkipReasonsAreDistinct(t *testing.T) {
	for _, r := range []SkipReason{SkipBusy, SkipBatchLocked, SkipInterrupted} {
		if r == "" {
			t.Fatal("跳过原因不能是空值")
		}
	}
	seen := map[SkipReason]bool{}
	for _, r := range []SkipReason{SkipBusy, SkipBatchLocked, SkipInterrupted} {
		if seen[r] {
			t.Fatalf("跳过原因重复: %q", r)
		}
		seen[r] = true
	}
}

// —— 以下是并发批量的确定性测试：全部走 runBatchWith 注入的假 runOne。
//
// 为什么不用"让假 ssh 睡一会儿再看墙钟"：那种断言在 CI 上必然偶发（机器慢一点就红），
// 而这里要钉的是**结构**——同时在跑几台、结果保序、锁什么时候放、中断怎么分类。

// TestEffectiveConcurrency 钉住并发度的取值链与**硬上限**：超上限是错误而不是钳值。
// 静默钳到 16 会让人以为"我设的 100 生效了"，而它直接等于最坏情况下同时处于窗口的机器数。
func TestEffectiveConcurrency(t *testing.T) {
	cases := []struct {
		name                        string
		explicit, configured, nodes int
		want                        int
		wantErr                     bool
	}{
		{"没给就用配置", 0, 4, 100, 4, false},
		{"给了就用给的", 6, 4, 100, 6, false},
		{"配置也没给就用内置默认", 0, 0, 100, config.DefaultConcurrency, false},
		{"比节点数还大就只起这么多", 8, 4, 3, 3, false},
		{"1 表示一次一台", 1, 4, 100, 1, false},
		{"上限本身是合法的", config.MaxConcurrency, 4, 100, config.MaxConcurrency, false},
		{"超上限必须报错", config.MaxConcurrency + 1, 4, 100, 0, true},
		{"配置里超上限也要报错", 0, config.MaxConcurrency + 1, 100, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := EffectiveConcurrency(c.explicit, c.configured, c.nodes)
			if c.wantErr {
				if err == nil {
					t.Fatalf("应当报错（%d 超出 1-%d）", got, config.MaxConcurrency)
				}
				return
			}
			if err != nil {
				t.Fatalf("不该报错: %v", err)
			}
			if got != c.want {
				t.Fatalf("EffectiveConcurrency(%d, %d, %d) = %d，期望 %d",
					c.explicit, c.configured, c.nodes, got, c.want)
			}
		})
	}
}

// TestRunBatchRunsAtMostConcurrencyAtATime 钉住并发本身：同时在窗口里的机器数必须**恰好**
// 等于并发度——少了就不是并发，多了就是破了上限（而这个数字就是最坏情况下同时在 limbo 的台数）。
//
// 用屏障而不是睡眠来断言：等第 conc 台一起进来再放行，所以断言是确定性的。
func TestRunBatchRunsAtMostConcurrencyAtATime(t *testing.T) {
	cfg, _ := testBatchInputs(t)
	const conc = 4
	nodes := []string{"192.0.2.54", "192.0.2.55", "192.0.2.56", "192.0.2.57", "192.0.2.58",
		"192.0.2.59", "192.0.2.60", "192.0.2.61", "192.0.2.62", "192.0.2.63"}

	var (
		mu      sync.Mutex
		live    int
		maxLive int
		entered int
	)
	full := make(chan struct{})    // 第 conc 台同时进来
	release := make(chan struct{}) // 一起放行
	runOne := func(_ context.Context, opts Options) (*Result, error) {
		mu.Lock()
		live++
		entered++
		if live > maxLive {
			maxLive = live
		}
		n := entered
		mu.Unlock()
		if n == conc {
			close(full)
		}
		<-release
		mu.Lock()
		live--
		mu.Unlock()
		return &Result{NodeName: opts.Node}, nil
	}

	type runResult struct {
		items []BatchItem
		err   error
	}
	done := make(chan runResult, 1)
	go func() {
		items, err := runBatchWith(context.Background(),
			Options{To: "cluster-b", Concurrency: conc}, nodes, cfg, testLogger(), runOne)
		done <- runResult{items, err}
	}()

	select {
	case <-full:
	case <-time.After(5 * time.Second):
		t.Fatalf("同时进窗口的机器数没到 %d（说明没并发；实际峰值 %d）", conc, maxLive)
	}
	close(release)
	out := <-done
	if out.err != nil {
		t.Fatalf("并发执行不该返回错误: %v", out.err)
	}
	if maxLive != conc {
		t.Fatalf("同时在窗口里的机器数峰值 = %d，期望恰好 %d（上限不能被突破）", maxLive, conc)
	}
	if len(out.items) != len(nodes) {
		t.Fatalf("结果数 = %d，期望 %d", len(out.items), len(nodes))
	}
	for i, it := range out.items {
		if it.Node != nodes[i] {
			t.Fatalf("第 %d 项 = %q，期望 %q（顺序即列表顺序）", i, it.Node, nodes[i])
		}
		if it.Failed() {
			t.Fatalf("第 %d 项（%s）不该失败: %v", i, it.Node, it.Err)
		}
	}
}

// TestRunBatchPreservesListOrderRegardlessOfFinishOrder：结果必须按下标写回。
// 表尾的逐台重跑命令与 --report 的 items[] 都靠这个顺序被人读、被 jq 读；
// 一旦按"完成顺序"收集，人就会照着错的顺序去处理机器。
func TestRunBatchPreservesListOrderRegardlessOfFinishOrder(t *testing.T) {
	cfg, _ := testBatchInputs(t)
	nodes := []string{"node-a", "node-b", "node-c", "node-d"}
	delay := map[string]time.Duration{
		"node-a": 120 * time.Millisecond, // 第 1 台最慢 → 最后完成
		"node-b": 90 * time.Millisecond,
		"node-c": 60 * time.Millisecond,
		"node-d": 10 * time.Millisecond, // 最后启动、最先完成
	}
	runOne := func(ctx context.Context, opts Options) (*Result, error) {
		select {
		case <-time.After(delay[opts.Node]):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &Result{NodeName: opts.Node}, nil
	}
	items, err := runBatchWith(context.Background(),
		Options{To: "cluster-b", Concurrency: len(nodes)}, nodes, cfg, testLogger(), runOne)
	if err != nil {
		t.Fatal(err)
	}
	for i, it := range items {
		if it.Node != nodes[i] {
			t.Fatalf("第 %d 项 = %q，期望 %q（结果按列表顺序，不按完成顺序）", i, it.Node, nodes[i])
		}
	}
	// 顺带确认"完成顺序确实与列表顺序相反"，否则这个测试什么也没测到。
	if items[0].Elapsed <= items[len(items)-1].Elapsed {
		t.Fatalf("第 1 台（%s）耗时 %v 应当比最后启动的那台（%s）的 %v 长：完成顺序没被反转，测试失去意义",
			items[0].Node, items[0].Elapsed, items[len(items)-1].Node, items[len(items)-1].Elapsed)
	}
}

// TestRunBatchHoldsBatchLockUntilWorkersFinish 钉住锁的释放时机：worker 还在窗口里动的时候，
// 批次锁必须**还被持有**——"看起来结束了"却已经放锁，等于让另一个作业插进来，
// 而那几台机器正好停在不可逆窗口中间。
func TestRunBatchHoldsBatchLockUntilWorkersFinish(t *testing.T) {
	cfg, _ := testBatchInputs(t)
	lock := filepath.Join(t.TempDir(), "batch.lock")
	inFlight := make(chan struct{})
	unblock := make(chan struct{})
	var once sync.Once
	runOne := func(context.Context, Options) (*Result, error) {
		once.Do(func() { close(inFlight) })
		<-unblock
		return &Result{}, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := runBatchWith(context.Background(),
			Options{To: "cluster-b", LockFile: lock, Concurrency: 2},
			[]string{"192.0.2.54", "192.0.2.55"}, cfg, testLogger(), runOne)
		done <- err
	}()

	<-inFlight
	if _, err := AcquireFileLock(lock); !errors.Is(err, ErrBatchBusy) {
		t.Fatalf("worker 还在跑时批次锁就被放开了（另一个作业会插进来），实际 err=%v", err)
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatalf("批量执行不该返回错误: %v", err)
	}
	release, err := AcquireFileLock(lock)
	if err != nil {
		t.Fatalf("批量结束后锁应当已经释放，实际 %v", err)
	}
	release()
}

// TestRunBatchInterruptMarksOnlyUnstartedAsSkipped 钉住中断的分类：
// 已经在跑的机器是**被碰过的**（可能停在 limbo）→ 算失败，要人跟进；
// 连 Run 都没进的 → 未执行，重跑即可。把两者混成一种，表就读不出该去救哪几台。
func TestRunBatchInterruptMarksOnlyUnstartedAsSkipped(t *testing.T) {
	cfg, _ := testBatchInputs(t)
	const conc = 2
	nodes := []string{"192.0.2.54", "192.0.2.55", "192.0.2.56", "192.0.2.57", "192.0.2.58"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu      sync.Mutex
		entered int
	)
	inWindow := make(chan struct{})
	runOne := func(ctx context.Context, _ Options) (*Result, error) {
		mu.Lock()
		entered++
		n := entered
		mu.Unlock()
		if n == conc {
			close(inWindow)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}

	type runResult struct {
		items []BatchItem
		err   error
	}
	done := make(chan runResult, 1)
	go func() {
		items, err := runBatchWith(ctx, Options{To: "cluster-b", Concurrency: conc},
			nodes, cfg, testLogger(), runOne)
		done <- runResult{items, err}
	}()

	select {
	case <-inWindow: // 两台已经在窗口里
	case <-time.After(5 * time.Second):
		t.Fatalf("没等到 %d 台同时进入窗口（并发没生效）", conc)
	}
	cancel() // 现在中断
	out := <-done

	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("中断应当把 ctx.Err() 返回给调用方（退出码 3 靠它），实际 %v", out.err)
	}
	if len(out.items) != len(nodes) {
		t.Fatalf("被中断的节点也要出现在结果里，实际 %d 条", len(out.items))
	}
	for i, it := range out.items {
		if i < conc {
			if it.Skipped || !it.Failed() {
				t.Errorf("%s 在窗口里被中断，必须算失败（可能停在 limbo），实际 %+v", it.Node, it)
			}
			continue
		}
		if !it.Skipped || it.SkipReason != SkipInterrupted || it.Failed() {
			t.Errorf("%s 连 Run 都没进，必须是「未执行/已中断」，实际 %+v", it.Node, it)
		}
	}
}

// TestRunBatchElapsedReflectsConcurrency 钉住 D1 口径：报告里的 elapsedMs 是**本次实际总耗时**
// （真实流逝），不是逐台耗时之和——4 台并发各 60ms：真实流逝约 60ms，逐台求和约 240ms，
// 必须报前者（否则并发跑完却报出串行的耗时，人没法用它判断这次作业到底花了多久）。
func TestRunBatchElapsedReflectsConcurrency(t *testing.T) {
	cfg, _ := testBatchInputs(t)
	nodes := []string{"192.0.2.54", "192.0.2.55", "192.0.2.56", "192.0.2.57"}
	runOne := func(ctx context.Context, _ Options) (*Result, error) {
		select {
		case <-time.After(60 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &Result{Path: PathSource}, nil
	}
	started := time.Now()
	items, err := runBatchWith(context.Background(), Options{To: "cluster-b", Concurrency: len(nodes)},
		nodes, cfg, testLogger(), runOne)
	if err != nil {
		t.Fatal(err)
	}

	var sum int64
	for _, it := range items {
		sum += it.Elapsed.Milliseconds()
	}
	if sum < 200 {
		t.Fatalf("逐台耗时之和 = %dms，期望约 240ms（每台都真的跑了 60ms）", sum)
	}

	rep := NewReport(ReportKindApply, "9.9.9", "cluster-b", false, started)
	rep.AddItems(items)
	if rep.ElapsedMS > 200 {
		t.Fatalf("报告 elapsedMs = %dms：这是逐台求和（把并发算成了串行）；真实流逝应当约 60ms", rep.ElapsedMS)
	}
	if rep.Summary.ElapsedMS != rep.ElapsedMS {
		t.Fatalf("summary.elapsedMs = %d 必须与顶层 %d 同源", rep.Summary.ElapsedMS, rep.ElapsedMS)
	}
}
