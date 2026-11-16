package cli

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 说明列的三种结果（contract-submit §4.1 + CLI 设计）：
//   - movable = 是 → "可搬"（不加时间、不加解释）；
//   - movable = 否 且 hub 给了剩余秒数 → "冷却中，还剩 Xm（--force-cooling 可放行）"；
//   - 其余（含旧 hub 没有该字段）→ 原样回退 hub 的原因，绝不把"没有字段"读成"已过冷却"。

func TestReasonTextMovableYesIsJustCanMove(t *testing.T) {
	n := clusterMembershipOf("cn01", "m1", "maas")
	n.Movable = hub.MovableYes
	n.MovableReason = "full member of maas; cooldown passed"
	if got := nodeRowOf(n).Reason; got != "movable" {
		t.Fatalf("reason = %q, want movable", got)
	}
}

func TestReasonTextCoolingShowsRemaining(t *testing.T) {
	n := clusterMembershipOf("cn01", "m1", "maas")
	n.Movable = hub.MovableNo
	n.MovableReason = "cn01 Node age in source cluster 1m < cooldown 2h0m0s"
	secs := int64(12*60 + 30) // 12m30s → 向上取整为 13m
	n.CooldownRemainingSeconds = &secs
	row := nodeRowOf(n)
	if want := "cooling down, 13m left (--force-cooling lets it through)"; row.Reason != want {
		t.Fatalf("reason = %q, want %q", row.Reason, want)
	}
	if row.Cooldown != "13m" {
		t.Errorf("Cooldown = %q, want 13m", row.Cooldown)
	}
}

func TestReasonTextOldHubFallsBackToHubText(t *testing.T) {
	// 旧 hub 不提供 cooldown_remaining_seconds：字段为 nil。必须回退到 hub 原文，
	// 绝不能因为"没有这个字段"就显示成"可搬"或"冷却已过"。
	n := clusterMembershipOf("cn01", "m1", "maas")
	n.Movable = hub.MovableNo
	n.MovableReason = "cn01 Node age in source cluster 1m < cooldown 2h0m0s: a freshly moved node is not moved again immediately"
	n.CooldownRemainingSeconds = nil
	if got := nodeRowOf(n).Reason; got != n.MovableReason {
		t.Fatalf("old hub should fall back to the original text, got %q", got)
	}
}

func TestReasonTextZeroRemainingIsNotCoolingDone(t *testing.T) {
	// 冷却已过 hub 不会填字段；即便被错误地填成 0，CLI 也不能显示成"还剩 0m"。
	n := clusterMembershipOf("cn01", "m1", "maas")
	n.Movable = hub.MovableNo
	n.MovableReason = "reason"
	zero := int64(0)
	n.CooldownRemainingSeconds = &zero
	if got := nodeRowOf(n).Reason; strings.Contains(got, "0m left") {
		t.Fatalf("0 seconds must not display as '0m left', got %q", got)
	}
}

func TestCooldownLeftTextRoundsUpAndNeverZero(t *testing.T) {
	cases := []struct {
		secs int64
		want string
	}{
		{1, "1m"},
		{60, "1m"},
		{61, "2m"},
		{59 * 60, "59m"},
		{60 * 60, "1h00m"},
		{60*60 + 1, "1h01m"}, // 3601 秒 = 1h00m01s，向上取整到分钟是 1h01m
		{119*60 + 30, "2h00m"},
	}
	for _, tc := range cases {
		if got := cooldownLeftText(tc.secs); got != tc.want {
			t.Errorf("cooldownLeftText(%d) = %q, want %q", tc.secs, got, tc.want)
		}
	}
}

func TestStatusShowsZeroRegisteredClusters(t *testing.T) {
	// 注册表里有 mlops、但没有任何 mlops 节点：必须显示 "节点 mlops 0 台"，不能省略。
	app, out, _ := moveApp()
	app.printNodes([]*wire.NodeStatus{clusterMembershipOf("cn01", "m1", "maas")}, []string{"maas", "mlops"}, true)
	got := out.String()
	if !strings.Contains(got, "nodes mlops 0") {
		t.Fatalf("a registered cluster with no nodes must show 0 machines:\n%s", got)
	}
	if !strings.Contains(got, "nodes maas 1, all online") {
		t.Fatalf("maas summary is wrong:\n%s", got)
	}
}

func TestStatusListsOnlyOfflineNodeNames(t *testing.T) {
	on := clusterMembershipOf("cn01", "m1", "maas")
	off := clusterMembershipOf("cn02", "m2", "maas")
	off.Online = false
	off.LastHeartbeatUnix = 0 // 从未心跳
	app, out, _ := moveApp()
	app.printNodes([]*wire.NodeStatus{on, off}, []string{"maas"}, true)
	got := out.String()
	if !strings.Contains(got, "nodes maas 2, 1 online, 1 offline: cn02 (never heartbeat)") {
		t.Fatalf("offline summary is wrong:\n%s", got)
	}
	if strings.Contains(got, "cn01") {
		t.Errorf("online nodes should not be listed one by one:\n%s", got)
	}
}

func TestStatusSaysSoWhenRegistryUnreadable(t *testing.T) {
	// 注册表读不出来：无法补出 0 台的集群，必须明说，而不是静默漏掉。
	app, out, _ := moveApp()
	app.printNodes([]*wire.NodeStatus{clusterMembershipOf("cn01", "m1", "maas")}, nil, false)
	if !strings.Contains(out.String(), "cluster registry unreadable") {
		t.Fatalf("must explain when the registry cannot be read:\n%s", out.String())
	}
}
