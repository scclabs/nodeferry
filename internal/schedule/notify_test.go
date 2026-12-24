package schedule

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// 同一 verdict 连续出现只告一次；中间隔了别的 verdict（状态翻转）才再告。
func TestDedupSameVerdictFiresOnce(t *testing.T) {
	d := &Dedup{}
	if !d.ShouldFire(VerdictGuardFailed) {
		t.Fatal("first guard_failed must fire")
	}
	for i := 0; i < 5; i++ {
		if d.ShouldFire(VerdictGuardFailed) {
			t.Fatalf("repeat #%d fired again", i)
		}
	}
	// 状态翻转：中间出现过 deadline_miss，再 guard_failed 是新故障，要告。
	if !d.ShouldFire(VerdictDeadlineMiss) {
		t.Fatal("verdict change must fire")
	}
	if !d.ShouldFire(VerdictGuardFailed) {
		t.Fatal("returning to guard_failed after a different verdict must fire")
	}
}

// 安静周期（如 converged / act）通过 Observe 记录状态翻转，后续再次进入同一告警 verdict 时必须再告。
func TestDedupObserveResetsAfterQuietVerdict(t *testing.T) {
	d := &Dedup{}
	if !d.ShouldFire(VerdictGuardFailed) {
		t.Fatal("first guard_failed must fire")
	}
	for i := 0; i < 3; i++ {
		if d.ShouldFire(VerdictGuardFailed) {
			t.Fatalf("repeat guard_failed #%d must be suppressed", i)
		}
	}
	// 恢复 converged 后再次 guard_failed：新一次故障必须告出。
	d.Observe(VerdictConverged)
	if !d.ShouldFire(VerdictGuardFailed) {
		t.Fatal("guard_failed after Observe(converged) must fire")
	}
	if d.ShouldFire(VerdictGuardFailed) {
		t.Fatal("consecutive guard_failed after re-alert must be suppressed")
	}

	// moved 经 converged 后再次 moved 必须告出。
	if !d.ShouldFire(VerdictMoved) {
		t.Fatal("first moved must fire")
	}
	d.Observe(VerdictConverged)
	if !d.ShouldFire(VerdictMoved) {
		t.Fatal("second moved after Observe(converged) must fire")
	}

	// move_failed 经安静 act（同边界已 fired）后再次 move_failed 必须告出。
	if !d.ShouldFire(VerdictMoveFailed) {
		t.Fatal("first move_failed must fire")
	}
	d.Observe(VerdictAct)
	if !d.ShouldFire(VerdictMoveFailed) {
		t.Fatal("second move_failed after Observe(act) must fire")
	}
}

// 无事可告的结论不产生事件。
func TestNotifyFilterQuietVerdicts(t *testing.T) {
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	for _, v := range []Verdict{VerdictDisabled, VerdictHeld, VerdictConverged, VerdictWaiting, VerdictAct, VerdictMoved} {
		if e := NotifyFilter(Result{Verdict: v}, at); e != nil {
			t.Errorf("verdict %s produced event %+v, want nil", v, e)
		}
	}
}

// guard_failed 的事件要带原因（日历过期、时区错……），告警必须可行动。
func TestNotifyFilterGuardFailedCarriesReason(t *testing.T) {
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	e := NotifyFilter(Result{Verdict: VerdictGuardFailed, Reason: "calendar expired"}, at)
	if e == nil {
		t.Fatal("guard_failed must notify")
	}
	if !strings.Contains(e.Reason, "calendar expired") {
		t.Fatalf("reason = %q, want the guard error inside", e.Reason)
	}
	if e.Verdict != string(VerdictGuardFailed) {
		t.Fatalf("verdict = %q", e.Verdict)
	}
}

// deadline_miss 也告：本次收敛放弃，人工要查为何长期占用。
func TestNotifyFilterDeadlineMiss(t *testing.T) {
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	if e := NotifyFilter(Result{Verdict: VerdictDeadlineMiss}, at); e == nil {
		t.Fatal("deadline_miss must notify")
	}
}

// 事件 JSON 字段：time / verdict / reason——告警命令的 stdin 契约。
func TestMarshalEvent(t *testing.T) {
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	b, err := MarshalEvent(NewEvent(at, VerdictGuardFailed, "calendar expired"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("event is not flat JSON: %v (%s)", err, b)
	}
	for _, k := range []string{"time", "verdict", "reason"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing key %q in %s", k, b)
		}
	}
}
