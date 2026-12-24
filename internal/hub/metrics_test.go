package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

func TestMetricsHandlerRendersCoreMetrics(t *testing.T) {
	dir := t.TempDir()
	calPath := filepath.Join(dir, "cal.tsv")
	if err := os.WriteFile(calPath, []byte("# 覆盖至 2026-12-31\n"), 0o600); err != nil {
		t.Fatalf("write calendar: %v", err)
	}

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	started := now.Add(-120 * time.Second)
	fp := "1f0c2d3e4f5061728394a5b6c7d8e9f0a1b2c3d4e5f60718293a4b5c6d7e9a8b"
	reg, err := registry.New([]registry.Cluster{{
		Name:          "cluster-a",
		ControlPlanes: []string{"192.0.2.31"},
		CAFingerprint: fp,
	}})
	if err != nil {
		t.Fatalf("registry.New: %v", err)
	}

	cfg, err := rolecfg.DefaultHub()
	if err != nil {
		t.Fatalf("DefaultHub: %v", err)
	}
	cfg.Schedule.Enabled = true
	cfg.Schedule.Timezone = "UTC"
	cfg.Schedule.Calendar = calPath

	sess := newSessions(func() time.Time { return now }, 45*time.Second)
	sess.hello("0123456789abcdef0123456789abcdef", "gpu-1", "192.0.2.50:12345", "0.10.1", nodefacts.Identity{
		CollectedAt:    now,
		CAFingerprint:  fp,
		KubeletConf:    true,
		ClientCertCN:   "system:node:gpu-1",
		KubeletActive:  true,
		ProxyUpstreams: []string{"192.0.2.31"},
	})

	srv := &Server{
		cfg:       cfg,
		reg:       reg,
		sessions:  sess,
		batches:   newBatches(func() time.Time { return now }),
		log:       discardLogger{},
		now:       func() time.Time { return now },
		startedAt: started,
	}

	h := srv.MetricsHandler()

	// POST 应返回 405。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /metrics status = %d, want 405", rec.Code)
	}

	// GET /metrics 应返回核心指标。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"nodeferry_hub_uptime_seconds 120.000",
		`nodeferry_nodes_total{state="online"} 1`,
		`nodeferry_nodes_total{state="offline"} 0`,
		`nodeferry_nodes_membership{cluster="cluster-a",membership="assigned"} 1`,
		"nodeferry_batch_running 0",
		`nodeferry_batches_total{state="running"} 0`,
		"nodeferry_schedule_calendar_remaining_days 20",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics body missing %q:\n%s", want, body)
		}
	}
}
