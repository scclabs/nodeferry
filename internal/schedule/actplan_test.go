package schedule

import (
	"testing"
	"time"
)

func actResult(desired Target, verdict Verdict, drifted ...string) Result {
	rows := []Row{}
	for _, n := range drifted {
		rows = append(rows, Row{Node: n, Verdict: "drift"})
	}
	return Result{Desired: desired, Verdict: verdict, Rows: rows}
}

var (
	bound7  = rfc("2026-11-20T07:00:00+08:00")
	wait15m = 15 * time.Minute
)

// 07:00 边界、窗口内、方向正确、有漂移节点 → 发起，且只包含漂移节点。
func TestDecideActFiresAtWorkBoundary(t *testing.T) {
	r := actResult(TargetWork, VerdictAct, "n1", "n2")
	d := DecideAct(r, rfc("2026-11-20T07:02:00+08:00"), bound7, wait15m, TargetWork, false)
	if !d.Fire {
		t.Fatalf("not fired: %s", d.Reason)
	}
	if d.Target != TargetWork || len(d.Nodes) != 2 {
		t.Fatalf("target=%s nodes=%v, want work and 2 nodes", d.Target, d.Nodes)
	}
}

// 边界之前不发起：不能提前把 maas 节点拉走。
func TestDecideActNotBeforeBoundary(t *testing.T) {
	r := actResult(TargetWork, VerdictAct, "n1")
	d := DecideAct(r, rfc("2026-11-20T06:59:00+08:00"), bound7, wait15m, TargetWork, false)
	if d.Fire {
		t.Fatal("fired before the boundary")
	}
}

// 超过截止窗口不发起：不补跑。
func TestDecideActNotAfterDeadline(t *testing.T) {
	r := actResult(TargetWork, VerdictAct, "n1")
	d := DecideAct(r, rfc("2026-11-20T07:20:00+08:00"), bound7, wait15m, TargetWork, false)
	if d.Fire {
		t.Fatal("fired after the deadline; must not catch up")
	}
}

// 同一边界只发一次。
func TestDecideActOncePerBoundary(t *testing.T) {
	r := actResult(TargetWork, VerdictAct, "n1")
	d := DecideAct(r, rfc("2026-11-20T07:02:00+08:00"), bound7, wait15m, TargetWork, true)
	if d.Fire {
		t.Fatal("fired twice for the same boundary")
	}
}

// 方向与边界不符不发起：07:00 边界不许往 mlops 搬。
func TestDecideActDirectionMustMatchBoundary(t *testing.T) {
	r := actResult(TargetOff, VerdictAct, "n1")
	d := DecideAct(r, rfc("2026-11-20T07:02:00+08:00"), bound7, wait15m, TargetWork, false)
	if d.Fire {
		t.Fatal("fired work boundary with an off desired direction")
	}
}

// 结论不是 act（如 waiting/converged/guard_failed）不发起。
func TestDecideActOnlyOnActVerdict(t *testing.T) {
	for _, v := range []Verdict{VerdictWaiting, VerdictConverged, VerdictGuardFailed, VerdictHeld, VerdictBusy} {
		r := actResult(TargetWork, v, "n1")
		if d := DecideAct(r, rfc("2026-11-20T07:02:00+08:00"), bound7, wait15m, TargetWork, false); d.Fire {
			t.Fatalf("fired on verdict %s", v)
		}
	}
}

// 没有漂移节点不发起（act 结论但节点全部已在位，不应发空批次）。
func TestDecideActNoDriftNoFire(t *testing.T) {
	r := actResult(TargetWork, VerdictAct)
	d := DecideAct(r, rfc("2026-11-20T07:02:00+08:00"), bound7, wait15m, TargetWork, false)
	if d.Fire {
		t.Fatal("fired an empty batch")
	}
}
