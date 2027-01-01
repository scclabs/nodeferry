package hub

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/schedule"
)

// MetricsHandler 返回只读的 Prometheus text exposition format (0.0.4) HTTP 处理器。
//
// 零第三方依赖，仅暴露聚合后的运行指标，不输出任何凭据、token 或业务 Pod 明细。
func (s *Server) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", s.handleMetrics)
	return mux
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(s.renderMetrics()))
}

func (s *Server) renderMetrics() string {
	now := s.now()
	var b strings.Builder

	// 1. hub 运行时长。
	uptime := now.Sub(s.startedAt).Seconds()
	if uptime < 0 {
		uptime = 0
	}
	b.WriteString("# HELP nodeferry_hub_uptime_seconds Hub process uptime in seconds.\n")
	b.WriteString("# TYPE nodeferry_hub_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "nodeferry_hub_uptime_seconds %.3f\n", uptime)

	// 2. 在线/离线节点数与按集群/归属态分布。
	var onlineN, offlineN int
	type memberKey struct {
		cluster    string
		membership string
	}
	memberCounts := map[memberKey]int{}
	if s.sessions != nil {
		for _, v := range s.sessions.views() {
			if v.Online {
				onlineN++
			} else {
				offlineN++
			}
			m := contract.DeriveMembership(v.Identity, s.reg)
			memberCounts[memberKey{cluster: m.Cluster, membership: string(m.State)}]++
		}
	}
	b.WriteString("# HELP nodeferry_nodes_total Number of known nodes by online state.\n")
	b.WriteString("# TYPE nodeferry_nodes_total gauge\n")
	fmt.Fprintf(&b, "nodeferry_nodes_total{state=\"online\"} %d\n", onlineN)
	fmt.Fprintf(&b, "nodeferry_nodes_total{state=\"offline\"} %d\n", offlineN)

	b.WriteString("# HELP nodeferry_nodes_membership Number of known nodes by cluster and membership state.\n")
	b.WriteString("# TYPE nodeferry_nodes_membership gauge\n")
	keys := make([]memberKey, 0, len(memberCounts))
	for k := range memberCounts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].cluster != keys[j].cluster {
			return keys[i].cluster < keys[j].cluster
		}
		return keys[i].membership < keys[j].membership
	})
	for _, k := range keys {
		fmt.Fprintf(&b, "nodeferry_nodes_membership{cluster=%q,membership=%q} %d\n",
			promLabel(k.cluster), promLabel(k.membership), memberCounts[k])
	}

	// 3. 内存中的批次计数与运行中标志。
	batchCounts := map[string]int{
		"running":   0,
		"succeeded": 0,
		"failed":    0,
		"skipped":   0,
	}
	batchRunning := 0
	if s.batches != nil {
		for _, bt := range s.batches.list() {
			snap := bt.snapshot()
			batchCounts[snap.GetState()]++
			if snap.GetState() == "running" {
				batchRunning = 1
			}
		}
	}
	b.WriteString("# HELP nodeferry_batch_running Whether a migration batch is currently running (0 or 1).\n")
	b.WriteString("# TYPE nodeferry_batch_running gauge\n")
	fmt.Fprintf(&b, "nodeferry_batch_running %d\n", batchRunning)

	b.WriteString("# HELP nodeferry_batches_total Number of batches retained in hub memory by state.\n")
	b.WriteString("# TYPE nodeferry_batches_total gauge\n")
	for _, st := range []string{"running", "succeeded", "failed", "skipped"} {
		fmt.Fprintf(&b, "nodeferry_batches_total{state=%q} %d\n", st, batchCounts[st])
	}

	// 4. CA 与服务端证书剩余有效期（秒）。
	var certLines []string
	if s.ca != nil && s.ca.Cert != nil {
		certLines = append(certLines, fmt.Sprintf("nodeferry_cert_expiry_remaining_seconds{role=\"ca\"} %.0f\n",
			s.ca.Cert.NotAfter.Sub(now).Seconds()))
	}
	if strings.TrimSpace(s.cfg.PKI.ServerCert) != "" {
		if raw, err := os.ReadFile(s.cfg.PKI.ServerCert); err == nil {
			if leaf, err := identity.ParseCertPEM(raw); err == nil {
				certLines = append(certLines, fmt.Sprintf("nodeferry_cert_expiry_remaining_seconds{role=\"server\"} %.0f\n",
					leaf.NotAfter.Sub(now).Seconds()))
			}
		}
	}
	if len(certLines) > 0 {
		b.WriteString("# HELP nodeferry_cert_expiry_remaining_seconds Remaining validity of hub certificates in seconds.\n")
		b.WriteString("# TYPE nodeferry_cert_expiry_remaining_seconds gauge\n")
		for _, line := range certLines {
			b.WriteString(line)
		}
	}

	// 5. 定时调度日历剩余覆盖天数（仅在启用调度且日历可读时输出）。
	if s.cfg.Schedule.Enabled && strings.TrimSpace(s.cfg.Schedule.Calendar) != "" {
		if loc, err := s.cfg.Schedule.Location(); err == nil {
			if f, err := os.Open(s.cfg.Schedule.Calendar); err == nil {
				cal, parseErr := schedule.ParseCalendar(f, loc)
				_ = f.Close()
				if parseErr == nil {
					if _, days, ok := schedule.CalendarDaysRemaining(cal, now, loc); ok {
						b.WriteString("# HELP nodeferry_schedule_calendar_remaining_days Days remaining until schedule calendar coverage expires.\n")
						b.WriteString("# TYPE nodeferry_schedule_calendar_remaining_days gauge\n")
						fmt.Fprintf(&b, "nodeferry_schedule_calendar_remaining_days %d\n", days)
					}
				}
			}
		}
	}

	// 6. 结束通知积压与放弃数（仅在配置了通道时输出）。
	if s.sender != nil {
		stats := s.sender.Stats()
		b.WriteString("# HELP nodeferry_notify_pending Batch notifications waiting for delivery.\n")
		b.WriteString("# TYPE nodeferry_notify_pending gauge\n")
		for _, c := range s.cfg.Notify.Channels {
			fmt.Fprintf(&b, "nodeferry_notify_pending{channel=%q} %d\n", c.Type, stats[c.Type].Pending)
		}
		b.WriteString("# HELP nodeferry_notify_failed Abandoned batch notifications retained on disk.\n")
		b.WriteString("# TYPE nodeferry_notify_failed gauge\n")
		for _, c := range s.cfg.Notify.Channels {
			fmt.Fprintf(&b, "nodeferry_notify_failed{channel=%q} %d\n", c.Type, stats[c.Type].Failed)
		}
	}

	return b.String()
}

// promLabel 清理标签值里的换行与控制字符，避免破坏 Prometheus 文本行格式。
func promLabel(v string) string {
	v = strings.ReplaceAll(v, "\n", " ")
	v = strings.ReplaceAll(v, "\r", " ")
	return v
}

// startMetrics 在 metricsListen 非空时启动只读 HTTP 指标服务，返回关闭函数。
func (s *Server) startMetrics(ctx context.Context) (func(), error) {
	addr := strings.TrimSpace(s.cfg.MetricsListen)
	if addr == "" {
		return func() {}, nil
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen metrics %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           s.MetricsHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(lis); err != nil && err != http.ErrServerClosed {
			s.log.Warn("metrics HTTP server exited", "addr", addr, "err", err)
		}
	}()
	s.log.Info("metrics endpoint listening", "addr", addr, "path", "/metrics")
	stop := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), gracefulStopTimeout)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-done
	}
	return stop, nil
}
