package hub

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

func TestPolicyReloaderUpdatesAndFailsSafe(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nodeferry.yaml")

	id1 := "0123456789abcdef0123456789abcdef"
	id2 := "fedcba9876543210fedcba9876543210"

	cfg, err := rolecfg.DefaultHub()
	if err != nil {
		t.Fatalf("DefaultHub: %v", err)
	}
	cfg.Listen.Address = "192.0.2.10"
	cfg.Clusters = []registry.Cluster{{
		Name:          "cluster-a",
		ControlPlanes: []string{"192.0.2.31"},
		CAFingerprint: "1f0c2d3e4f5061728394a5b6c7d8e9f0a1b2c3d4e5f60718293a4b5c6d7e9a8b",
	}}
	cfg.Identity.Enrolled = []rolecfg.Node{{MachineID: id1, Name: "gpu-1"}}
	cfg.MinAgentVersion = "0.9.0"

	mtime := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	writeCfg := func(c rolecfg.Hub) {
		t.Helper()
		b, err := yaml.Marshal(c)
		if err != nil {
			t.Fatalf("marshal config: %v", err)
		}
		if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		mtime = mtime.Add(10 * time.Second)
		if err := os.Chtimes(cfgPath, mtime, mtime); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
		if _, err := rolecfg.LoadHub(rolecfg.Options{Path: cfgPath}); err != nil {
			t.Fatalf("LoadHub on written fixture failed: %v", err)
		}
	}
	writeCfg(cfg)

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg: cfg,
		log: discardLogger{},
		now: func() time.Time { return now },
	}
	rl := newPolicyReloader(cfgPath, cfg, srv)
	srv.policyRL = rl

	// 初始状态：id1 允许，id2 拒绝，minAgentVersion=0.9.0。
	pol := srv.policy()
	if _, ok := pol.identity.CanAccept(id1); !ok {
		t.Fatalf("expected id1 admitted initially")
	}
	if _, ok := pol.identity.CanAccept(id2); ok {
		t.Fatalf("expected id2 rejected initially")
	}
	if pol.minAgentVersion != "0.9.0" {
		t.Fatalf("minAgentVersion = %q, want 0.9.0", pol.minAgentVersion)
	}

	// 热更新：新增 id2，把 id1 从 enrolled 移至 revoked，修改 minAgentVersion 与 allowedCIDRs。
	cfg.Identity.Enrolled = []rolecfg.Node{{MachineID: id2, Name: "gpu-2"}}
	cfg.Identity.Revoked = []rolecfg.Node{{MachineID: id1, Name: "gpu-1"}}
	cfg.Identity.AllowedCIDRs = []string{"192.0.2.0/24"}
	cfg.MinAgentVersion = "0.10.0"
	writeCfg(cfg)
	now = now.Add(policyCheckInterval + time.Second)

	pol = srv.policy()
	if _, ok := pol.identity.CanAccept(id1); ok {
		t.Fatalf("expected revoked id1 rejected after reload")
	}
	if _, ok := pol.identity.CanAccept(id2); !ok {
		t.Fatalf("expected newly enrolled id2 admitted after reload")
	}
	if pol.minAgentVersion != "0.10.0" {
		t.Fatalf("minAgentVersion = %q, want 0.10.0", pol.minAgentVersion)
	}
	if len(pol.allowed) != 1 || pol.allowedText != "192.0.2.0/24" {
		t.Fatalf("allowed = %q, want 192.0.2.0/24", pol.allowedText)
	}

	// 写入损坏配置：fail-safe 保留上一份有效快照。
	if err := os.WriteFile(cfgPath, []byte("invalid: [yaml"), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	future := time.Now().Add(4 * time.Second)
	_ = os.Chtimes(cfgPath, future, future)
	now = now.Add(policyCheckInterval + time.Second)

	pol = srv.policy()
	if _, ok := pol.identity.CanAccept(id2); !ok {
		t.Fatalf("expected previous snapshot retained on broken config")
	}
	if pol.minAgentVersion != "0.10.0" {
		t.Fatalf("expected previous minAgentVersion retained, got %q", pol.minAgentVersion)
	}
}
