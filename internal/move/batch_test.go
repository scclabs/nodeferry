package move

import (
	"context"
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
