package move

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// failingSSH 生成一个总是连不上的假 ssh：用来验证"一台失败不中断整批"。
func failingSSH(t *testing.T) *sshx.Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho 'connect failed' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := sshx.New(sshx.Config{SSHPath: path, ConnectTimeout: 2e9, CommandTimeout: 2e9})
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
