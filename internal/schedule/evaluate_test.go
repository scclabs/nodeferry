package schedule

import (
	"errors"
	"testing"
	"time"
)

// baseFacts：5 台节点，3 台在 maas、2 台在 mlops，全部 assigned 且在线。
func baseFacts() []NodeFact {
	return []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n3", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n4", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n5", Cluster: "mlops", Membership: "assigned", Online: true},
	}
}

func basePlan(now string, facts []NodeFact) Plan {
	return Plan{
		Now:      rfc(now),
		Loc:      mustLoc("Asia/Shanghai"),
		Window:   mustWindow("07:00", "20:00"),
		Calendar: testCal(),
		WorkName: "maas",
		OffName:  "mlops",
		Nodes:    []string{"n1", "n2", "n3", "n4", "n5"},
		Facts:    facts,
		Enabled:  true,
	}
}

func rowOf(r Result, node string) Row {
	for _, row := range r.Rows {
		if row.Node == node {
			return row
		}
	}
	return Row{}
}

// 工作时段内，期望在 maas；mlops 上的 n4、n5 是漂移。
func TestEvaluateWorkTimeDriftActs(t *testing.T) {
	r := Evaluate(basePlan("2026-11-19T10:00:00+08:00", baseFacts()))
	if r.Desired != TargetWork {
		t.Fatalf("desired=%s, want work", r.Desired)
	}
	if r.Verdict != VerdictAct {
		t.Fatalf("verdict=%s, want act", r.Verdict)
	}
	if got := rowOf(r, "n4").Verdict; got != "drift" {
		t.Errorf("n4 verdict=%s, want drift", got)
	}
	if got := rowOf(r, "n1").Verdict; got != "in_place" {
		t.Errorf("n1 verdict=%s, want in_place", got)
	}
}

// 窗口外，期望在 mlops；maas 上的 3 台是漂移。
func TestEvaluateOffTimeDriftActs(t *testing.T) {
	r := Evaluate(basePlan("2026-11-19T21:00:00+08:00", baseFacts()))
	if r.Desired != TargetOff {
		t.Fatalf("desired=%s, want off", r.Desired)
	}
	if r.Verdict != VerdictAct {
		t.Fatalf("verdict=%s, want act", r.Verdict)
	}
	if got := rowOf(r, "n1").Verdict; got != "drift" {
		t.Errorf("n1 verdict=%s, want drift", got)
	}
}

// 所有节点都已在期望集群：converged，不动。
func TestEvaluateAllConvergedIsConverged(t *testing.T) {
	facts := []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n3", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n4", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n5", Cluster: "maas", Membership: "assigned", Online: true},
	}
	r := Evaluate(basePlan("2026-11-19T10:00:00+08:00", facts))
	if r.Verdict != VerdictConverged {
		t.Fatalf("verdict=%s, want converged", r.Verdict)
	}
}

// 非 assigned 的节点（如 incomplete）不可搬：不计入漂移，记为 skipped。
// 关键回归：一台搬不动的机器不能把整体判成 act。
func TestEvaluateNonAssignedNeverCountsAsDrift(t *testing.T) {
	facts := []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n3", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n4", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n5", Cluster: "mlops", Membership: "incomplete", Online: true},
	}
	r := Evaluate(basePlan("2026-11-19T10:00:00+08:00", facts))
	if r.Verdict != VerdictConverged {
		t.Fatalf("verdict=%s, want converged (incomplete node must not count as drift)", r.Verdict)
	}
	if got := rowOf(r, "n5").Verdict; got != "skipped" {
		t.Errorf("n5 verdict=%s, want skipped", got)
	}
}

// 视图里找不到的清单节点：记 unknown，不猜，也不算收敛。
func TestEvaluateMissingNodeIsUnknownNotConverged(t *testing.T) {
	facts := baseFacts()[:4] // 缺 n5
	p := basePlan("2026-11-19T10:00:00+08:00", facts)
	r := Evaluate(p)
	if got := rowOf(r, "n5").Verdict; got != "unknown" {
		t.Errorf("n5 verdict=%s, want unknown", got)
	}
}

// 有漂移且 hub 忙：未超截止 → waiting。
func TestEvaluateBusyBeforeDeadlineWaits(t *testing.T) {
	p := basePlan("2026-11-19T07:05:00+08:00", baseFacts())
	p.Busy = true
	p.Deadline = rfc("2026-11-19T07:15:00+08:00")
	r := Evaluate(p)
	if r.Verdict != VerdictWaiting {
		t.Fatalf("verdict=%s, want waiting", r.Verdict)
	}
}

// 有漂移且 hub 忙：超过截止 → deadline_miss。
func TestEvaluateBusyPastDeadlineMisses(t *testing.T) {
	p := basePlan("2026-11-19T07:16:00+08:00", baseFacts())
	p.Busy = true
	p.Deadline = rfc("2026-11-19T07:15:00+08:00")
	r := Evaluate(p)
	if r.Verdict != VerdictDeadlineMiss {
		t.Fatalf("verdict=%s, want deadline_miss", r.Verdict)
	}
}

// 未启用：disabled，不看节点。
func TestEvaluateDisabled(t *testing.T) {
	p := basePlan("2026-11-19T10:00:00+08:00", baseFacts())
	p.Enabled = false
	if r := Evaluate(p); r.Verdict != VerdictDisabled {
		t.Fatalf("verdict=%s, want disabled", r.Verdict)
	}
}

// hold 生效：held。
func TestEvaluateHeld(t *testing.T) {
	p := basePlan("2026-11-19T10:00:00+08:00", baseFacts())
	p.Held = true
	if r := Evaluate(p); r.Verdict != VerdictHeld {
		t.Fatalf("verdict=%s, want held", r.Verdict)
	}
}

// 守卫不过（如日历过期）：guard_failed，不退化成默认方向。
func TestEvaluateGuardErrorFailsClosed(t *testing.T) {
	p := basePlan("2026-11-19T10:00:00+08:00", baseFacts())
	p.GuardErr = errors.New("calendar expired")
	if r := Evaluate(p); r.Verdict != VerdictGuardFailed {
		t.Fatalf("verdict=%s, want guard_failed", r.Verdict)
	}
}

// 日历查询失败：Evaluate 必须按 guard_failed 处理，不能按默认方向搬。
func TestEvaluateCalendarErrorFailsClosed(t *testing.T) {
	p := basePlan("2026-11-19T10:00:00+08:00", baseFacts())
	p.Calendar = errCal{}
	if r := Evaluate(p); r.Verdict != VerdictGuardFailed {
		t.Fatalf("verdict=%s, want guard_failed on calendar error", r.Verdict)
	}
}

type errCal struct{}

func (errCal) IsWorkday(_ time.Time) (bool, error) {
	return false, ErrCalendarExpired
}

// rfc 解析 RFC3339 时间串（本文件统一用此格式；schedule_test.go 的 at() 用另一种格式）。
func rfc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// 清单里有节点不在视图中：结论不能是 converged（那是谎报）。应为 waiting：
// 不搬动，等视图补齐后下一次评估再判。
func TestEvaluateMissingNodeIsNotConverged(t *testing.T) {
	facts := baseFacts()[:4] // 缺 n5，其余都已在期望集群 maas 或 mlops
	p := basePlan("2026-11-19T10:00:00+08:00", facts)
	r := Evaluate(p)
	if r.Verdict == VerdictConverged {
		t.Fatalf("verdict=converged with a node missing from view: that is a false convergence claim")
	}
	if r.Verdict == VerdictAct {
		t.Fatalf("verdict=act with a node missing from view: must not move on incomplete facts")
	}
	if r.Verdict != VerdictWaiting {
		t.Fatalf("verdict=%s, want waiting", r.Verdict)
	}
}

// 部分离线不连坐：7 台在线漂移 + 1 台离线时，离线节点判为 offline 且隔离在搬运名单外，
// 整体结论为 act，DecideAct 只返回 7 台在线漂移节点。
func TestEvaluatePartialOfflineIsolatesOfflineFromAct(t *testing.T) {
	nodes := []string{"n1", "n2", "n3", "n4", "n5", "n6", "n7", "n8"}
	facts := []NodeFact{
		{Name: "n1", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n3", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n4", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n5", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n6", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n7", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n8", Cluster: "mlops", Membership: "assigned", Online: false},
	}
	p := basePlan("2026-11-19T07:02:00+08:00", facts)
	p.Nodes = nodes
	p.Deadline = rfc("2026-11-19T07:15:00+08:00")

	r := Evaluate(p)
	if r.Verdict != VerdictAct {
		t.Fatalf("verdict=%s, want act", r.Verdict)
	}
	offRow := rowOf(r, "n8")
	if offRow.Verdict != "offline" {
		t.Fatalf("n8 verdict=%s, want offline", offRow.Verdict)
	}
	if offRow.Current != "mlops" {
		t.Fatalf("n8 current=%s, want mlops", offRow.Current)
	}

	d := DecideAct(r, rfc("2026-11-19T07:02:00+08:00"), rfc("2026-11-19T07:00:00+08:00"), 15*time.Minute, TargetWork, false)
	if !d.Fire {
		t.Fatalf("DecideAct did not fire: %s", d.Reason)
	}
	wantNodes := []string{"n1", "n2", "n3", "n4", "n5", "n6", "n7"}
	if len(d.Nodes) != len(wantNodes) {
		t.Fatalf("DecideAct nodes=%v, want %v", d.Nodes, wantNodes)
	}
	for i, w := range wantNodes {
		if d.Nodes[i] != w {
			t.Fatalf("DecideAct nodes[%d]=%s, want %s (full=%v)", i, d.Nodes[i], w, d.Nodes)
		}
	}
}

// 离线判定优先于非 assigned（skipped）：离线节点统一标记为 offline。
func TestEvaluateOfflineTakesPrecedenceOverNonAssigned(t *testing.T) {
	facts := []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "mlops", Membership: "incomplete", Online: false},
	}
	p := basePlan("2026-11-19T07:05:00+08:00", facts)
	p.Nodes = []string{"n1", "n2"}
	p.Deadline = rfc("2026-11-19T07:15:00+08:00")

	r := Evaluate(p)
	if got := rowOf(r, "n2").Verdict; got != "offline" {
		t.Fatalf("n2 verdict=%s, want offline", got)
	}
	if r.Verdict != VerdictWaiting {
		t.Fatalf("verdict=%s, want waiting", r.Verdict)
	}
}

// 无在线漂移节点但存在离线受控节点：不能谎报 converged；
// 窗口内为 waiting，超过截止翻转为 deadline_miss。
func TestEvaluateOfflineWithoutDriftWaitsThenMissesDeadline(t *testing.T) {
	facts := []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: false},
	}

	before := basePlan("2026-11-19T07:05:00+08:00", facts)
	before.Nodes = []string{"n1", "n2"}
	before.Deadline = rfc("2026-11-19T07:15:00+08:00")
	if r := Evaluate(before); r.Verdict != VerdictWaiting {
		t.Fatalf("before deadline: verdict=%s, want waiting (must not claim converged)", r.Verdict)
	}

	atDeadline := before
	atDeadline.Now = rfc("2026-11-19T07:15:00+08:00")
	if r := Evaluate(atDeadline); r.Verdict != VerdictDeadlineMiss {
		t.Fatalf("at deadline: verdict=%s, want deadline_miss", r.Verdict)
	}

	// 零值截止时保持 waiting，不误报 deadline_miss。
	noDeadline := before
	noDeadline.Deadline = time.Time{}
	if r := Evaluate(noDeadline); r.Verdict != VerdictWaiting {
		t.Fatalf("zero deadline: verdict=%s, want waiting", r.Verdict)
	}
}
