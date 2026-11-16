package hub

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// cooldownRemaining 的语义是 `cooldown_remaining_seconds` 的线上约定（contract-submit §4.1）：
//   - 只在"还在冷却"时有值，且向上取整到秒；
//   - 冷却已过 / 不适用 / 没有 Node 对象 → nil，**绝不是 0**（0 会被读成"已过"）。

func TestCooldownRemainingBoundaries(t *testing.T) {
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	cooldown := 2 * time.Hour

	node := func(age time.Duration) *corev1.Node { return nodeAt("cn01", "192.0.2.1", now, age) }

	cases := []struct {
		name string
		age  time.Duration
		want *int64 // nil = 不该有字段
	}{
		{"刚搬来 1 分钟：还剩 119 分钟", time.Minute, ptr(int64(119 * 60))},
		{"还差 0.4 秒：向上取整为 1 秒（不能显示成 0）", cooldown - 400*time.Millisecond, ptr(1)},
		{"正好 2h：冷却已过（age >= cooldown），不是 0", cooldown, nil},
		{"超过 2h：已过，不是负数也不是 0", cooldown + time.Minute, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := cooldownRemainingOf(node(tc.age), cooldown, now)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("期望 nil（冷却已过），实际 %d", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("期望 %d，实际 nil", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("剩余秒数 = %d，期望 %d", *got, *tc.want)
			}
		})
	}
}

func TestCooldownRemainingNilWithoutNodeOrCooldown(t *testing.T) {
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	if got := cooldownRemainingOf(nil, 2*time.Hour, now); got != nil {
		t.Errorf("没有 Node 对象时应为 nil，实际 %d", *got)
	}
	if got := cooldownRemainingOf(nodeAt("cn01", "192.0.2.1", now, time.Minute), 0, now); got != nil {
		t.Errorf("冷却为 0（不设冷却）时应为 nil，实际 %d", *got)
	}
}

// 端到端：`nodes` 看到的 movable 与剩余秒数必须自洽（同一次 Node 读取）。
func TestMovableAndRemainingAgreeOnCooldown(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)
	f.srv.sourceNodes = func(string) (nodeReader, error) {
		return fakeNodes{nodes: map[string]*corev1.Node{
			testName: nodeAt(testName, "198.51.100.7", f.now, time.Minute),
		}}, nil
	}
	n, movable, reason := f.movable(t, true)
	if movable != MovableNo || !strings.Contains(reason, "cooldown") {
		t.Fatalf("冷却中应为 no 且原因点明冷却：movable=%q reason=%q", movable, reason)
	}
	if n.CooldownRemainingSeconds == nil {
		t.Fatalf("冷却中必须带剩余秒数（movable=no）")
	}
	if got := n.GetCooldownRemainingSeconds(); got <= 0 || got > int64((2*time.Hour)/time.Second) {
		t.Errorf("剩余秒数 = %d，应落在 (0, 2h]", got)
	}
}

func TestNoRemainingFieldWhenMovableYes(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)
	// 源集群里这台 3 小时前就在了：冷却已过，可搬。
	f.srv.sourceNodes = func(string) (nodeReader, error) {
		return fakeNodes{nodes: map[string]*corev1.Node{
			testName: nodeAt(testName, "198.51.100.7", f.now, 3*time.Hour),
		}}, nil
	}
	n, movable, _ := f.movable(t, true)
	if movable != MovableYes {
		t.Fatalf("冷却已过应为 yes，实际 %q", movable)
	}
	if n.CooldownRemainingSeconds != nil {
		t.Fatalf("movable=yes 时不得带剩余秒数（否则 CLI 会显示矛盾的状态），实际 %d", n.GetCooldownRemainingSeconds())
	}
}

func TestNoRemainingFieldWithoutMovableJudgement(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)
	n, _, _ := f.movable(t, false)
	if n.CooldownRemainingSeconds != nil {
		t.Fatalf("没有要求判可迁移（with_movable=false）时不应有剩余秒数")
	}
}

func ptr(v int64) *int64 { return &v }
