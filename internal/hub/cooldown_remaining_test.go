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
		{"just moved 1 minute ago: 119 minutes left", time.Minute, ptr(int64(119 * 60))},
		{"0.4 seconds left: rounded up to 1 second (must not display as 0)", cooldown - 400*time.Millisecond, ptr(1)},
		{"exactly 2h: cooldown has passed (age >= cooldown), not 0", cooldown, nil},
		{"over 2h: already passed, neither negative nor 0", cooldown + time.Minute, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := cooldownRemainingOf(node(tc.age), cooldown, now)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("expected nil (cooldown passed), got %d", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("expected %d, got nil", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("remaining seconds = %d, expected %d", *got, *tc.want)
			}
		})
	}
}

func TestCooldownRemainingNilWithoutNodeOrCooldown(t *testing.T) {
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	if got := cooldownRemainingOf(nil, 2*time.Hour, now); got != nil {
		t.Errorf("should be nil when there is no Node object, got %d", *got)
	}
	if got := cooldownRemainingOf(nodeAt("cn01", "192.0.2.1", now, time.Minute), 0, now); got != nil {
		t.Errorf("should be nil when cooldown is 0 (no cooldown), got %d", *got)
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
		t.Fatalf("during cooldown movable should be no and the reason should name the cooldown: movable=%q reason=%q", movable, reason)
	}
	if n.CooldownRemainingSeconds == nil {
		t.Fatalf("during cooldown the remaining seconds must be included (movable=no)")
	}
	if got := n.GetCooldownRemainingSeconds(); got <= 0 || got > int64((2*time.Hour)/time.Second) {
		t.Errorf("remaining seconds = %d, should fall in (0, 2h]", got)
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
		t.Fatalf("after cooldown movable should be yes, got %q", movable)
	}
	if n.CooldownRemainingSeconds != nil {
		t.Fatalf("movable=yes must not carry remaining seconds (or the CLI would show a contradictory state), got %d", n.GetCooldownRemainingSeconds())
	}
}

func TestNoRemainingFieldWithoutMovableJudgement(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil)
	n, _, _ := f.movable(t, false)
	if n.CooldownRemainingSeconds != nil {
		t.Fatalf("when movability was not requested (with_movable=false) there must be no remaining seconds")
	}
}

func ptr(v int64) *int64 { return &v }
