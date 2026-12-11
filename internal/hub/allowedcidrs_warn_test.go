package hub

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// TestHubWarnsWhenAllowedCIDRsEmpty 锁住契约 §2.2 的承诺："identity.allowedCIDRs 留空 = 关着，
// 启动时打 WARN 说清后果"。测的是 Run 的生产路径（listenNode），不是某个私有辅助函数：
// 门禁是否开着、是否可见，只有这一段决定。
//
// 留空时必须且只能出一条 WARN，且文案点名 identity.allowedCIDRs（运维靠它找到该填的键）；
// 配置了网段时不出 WARN（门禁开着是正常状态，不应制造噪声）。
func TestHubWarnsWhenAllowedCIDRsEmpty(t *testing.T) {
	warnsFor := func(t *testing.T, mutate func(*rolecfg.Hub)) []logRecord {
		t.Helper()
		f := newFixtureWith(t, mutate)
		lg := &levelLog{}
		f.srv.log = lg
		// 夹具的 listen.address 是文档地址段，绑不上；这里只换成回环地址，监听后立刻关闭。
		f.srv.cfg.Listen = rolecfg.Listen{Address: "127.0.0.1", Port: 0}
		lis, err := f.srv.listenNode()
		if err != nil {
			t.Fatalf("listenNode failed: %v", err)
		}
		_ = lis.Close()
		var warns []logRecord
		for _, r := range lg.snapshot() {
			if r.level == "warn" {
				warns = append(warns, r)
			}
		}
		return warns
	}

	warns := warnsFor(t, nil)
	if len(warns) != 1 || !strings.Contains(warns[0].msg, "identity.allowedCIDRs is empty") {
		t.Fatalf("allowedCIDRs empty: want exactly one warn naming identity.allowedCIDRs, got %+v", warns)
	}

	if warns := warnsFor(t, func(c *rolecfg.Hub) { c.Identity.AllowedCIDRs = []string{"192.0.2.0/24"} }); len(warns) != 0 {
		t.Fatalf("allowedCIDRs configured: want no warn, got %+v", warns)
	}
}
