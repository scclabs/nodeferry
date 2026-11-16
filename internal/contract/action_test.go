package contract

import (
	"testing"

	"github.com/scclabs/nodeferry/internal/wire"
)

// TestActionWhitelist 断言白名单就是契约里那六个：多一个少一个都要有人来解释。
func TestActionWhitelist(t *testing.T) {
	if len(AllActions) != 6 {
		t.Fatalf("allowlist should have 6 actions, got %d: %v", len(AllActions), AllActions)
	}
	want := []Action{ActionFacts, ActionPrep, ActionCutover, ActionJoin, ActionVerify, ActionReset}
	for i, a := range want {
		if AllActions[i] != a {
			t.Errorf("allowlist entry %d is %s, want %s (order follows contract §2)", i+1, AllActions[i], a)
		}
	}
}

// TestWireActionMappingIsComplete 断言线与领域两侧的动作集合完全一致：
// 加了动作忘改映射表、或映射表里留着已经不存在的动作，都会红。
func TestWireActionMappingIsComplete(t *testing.T) {
	for _, a := range AllActions {
		w, err := a.wireAction()
		if err != nil {
			t.Errorf("action %s has no wire-format mapping: %v", a, err)
			continue
		}
		back, err := actionFromWire(w)
		if err != nil {
			t.Errorf("action %s: wire format %s does not map back: %v", a, w, err)
			continue
		}
		if back != a {
			t.Errorf("action %s became %s after round trip", a, back)
		}
	}

	// 线格式里的每一个取值（UNSPECIFIED 除外）都必须有对应的领域动作。
	for name, num := range wire.Action_value {
		w := wire.Action(num)
		if w == wire.Action_UNSPECIFIED {
			continue
		}
		if _, ok := wireActionNames[w]; !ok {
			t.Errorf("wire action %s is not mapped (when adding an enum value, wireActionNames must be updated too)", name)
		}
	}
	if got, want := len(wireActionNames), len(wire.Action_name)-1; got != want {
		t.Errorf("mapping table has %d entries, wire format (without UNSPECIFIED) has %d", got, want)
	}

	// 未白名单的动作一律拒绝，不猜。
	if _, err := Action("hello").wireAction(); err == nil {
		t.Error("hello is not an action and should be rejected")
	}
	if _, err := actionFromWire(wire.Action_UNSPECIFIED); err == nil {
		t.Error("UNSPECIFIED should be rejected, not guessed as some action")
	}
}

// TestDestructiveActions 断言"同一节点同一时刻最多一个破坏性动作"这条规则的判据：
// cutover / join / reset 是破坏性的，facts / verify / prep 不是。
func TestDestructiveActions(t *testing.T) {
	want := map[Action]bool{
		ActionFacts:   false,
		ActionPrep:    false,
		ActionCutover: true,
		ActionJoin:    true,
		ActionVerify:  false,
		ActionReset:   true,
	}
	for a, w := range want {
		if got := a.Destructive(); got != w {
			t.Errorf("action %s: Destructive() is %v, want %v", a, got, w)
		}
	}
}

// TestIdentityChangingActions 断言"哪些动作会改写集群身份"这条判据。
//
// 它与 Destructive() 今天取值相同，但是**两条**判据：这条决定 agent 要不要在动作之后重新声明身份
// （hub 的归属快照会不会过期），那条决定能不能与别的动作并行下发。逐项钉住是为了让"新增动作时
// 忘了想这件事"变成一条红用例，而不是一台搬完还显示旧集群的机器。
func TestIdentityChangingActions(t *testing.T) {
	want := map[Action]bool{
		ActionFacts:   false,
		ActionPrep:    false,
		ActionCutover: true,
		ActionJoin:    true,
		ActionVerify:  false,
		ActionReset:   true,
	}
	for a, w := range want {
		if got := a.IdentityChanging(); got != w {
			t.Errorf("action %s: IdentityChanging() is %v, want %v", a, got, w)
		}
	}
	// 白名单里的每个动作都必须被这张表想清楚（漏一个 = 那条判据没人管）。
	for _, a := range AllActions {
		if _, ok := want[a]; !ok {
			t.Errorf("action %s is missing from this table: when adding an action, explicitly state whether it changes identity", a)
		}
	}
}

// TestParseAction 严格解析：只有契约里的名字可用。宽容会把"写错了"变成"看起来生效了"。
func TestParseAction(t *testing.T) {
	for _, a := range AllActions {
		got, err := ParseAction(string(a))
		if err != nil {
			t.Errorf("parsing %q failed: %v", a, err)
			continue
		}
		if got != a {
			t.Errorf("parsing %q gave %q", a, got)
		}
	}
	// hello / enroll / renew 是独立 RPC，不是动作；大小写与空白也不宽容。
	for _, bad := range []string{"", "FACTS", "prep ", " hello", "hello", "enroll", "renew", "reset-all"} {
		if _, err := ParseAction(bad); err == nil {
			t.Errorf("%q was accepted, should be rejected", bad)
		}
	}
}

// TestActionIDDerivation 断言幂等键的派生规则：批次 + 节点 + 动作，节点优先取 machine-id。
func TestActionIDDerivation(t *testing.T) {
	node := Node{Name: "gpu-a1", IP: "192.0.2.31", MachineID: "machine-1"}
	if got, want := ActionID("batch-1", node, ActionPrep), "batch-1/machine-1/prep"; got != want {
		t.Errorf("actionId is %q, want %q", got, want)
	}
	// machine-id 缺失时退化到 IP，再退化到名字：至少唯一，不会所有节点共用一个键。
	if got, want := ActionID("batch-1", Node{Name: "gpu-a1", IP: "192.0.2.31"}, ActionPrep), "batch-1/192.0.2.31/prep"; got != want {
		t.Errorf("without machine-id, actionId is %q, want %q", got, want)
	}
	if got, want := ActionID("batch-1", Node{Name: "gpu-a1"}, ActionJoin), "batch-1/gpu-a1/join"; got != want {
		t.Errorf("with only a name, actionId is %q, want %q", got, want)
	}
	// 三个维度任一不同，键就不同。
	base := ActionID("batch-1", node, ActionPrep)
	for _, other := range []string{
		ActionID("batch-2", node, ActionPrep),
		ActionID("batch-1", Node{Name: "gpu-a2", MachineID: "machine-2"}, ActionPrep),
		ActionID("batch-1", node, ActionCutover),
	} {
		if other == base {
			t.Errorf("different batch/node/action derived the same actionId %q", other)
		}
	}
}

// TestValidateEnvelope 断言外壳的自洽检查：actionId 与动作名是硬要求，载荷允许为空。
func TestValidateEnvelope(t *testing.T) {
	ok := Envelope{ActionID: "batch-1/gpu-a1/prep", Action: ActionPrep, Payload: []byte{0x01}}
	if err := ValidateEnvelope(&ok); err != nil {
		t.Errorf("valid envelope was rejected: %v", err)
	}
	// proto3 里全默认值的 message 序列化出来就是 0 字节：载荷为空必须合法。
	emptyPayload := Envelope{ActionID: "batch-1/gpu-a1/facts", Action: ActionFacts}
	if err := ValidateEnvelope(&emptyPayload); err != nil {
		t.Errorf("empty payload was rejected (FactsArgs{} is 0 bytes): %v", err)
	}
	for name, env := range map[string]*Envelope{
		"empty envelope":          nil,
		"missing idempotency key": {Action: ActionPrep, Payload: []byte{1}},
		"invalid action":          {ActionID: "x", Action: "hello", Payload: []byte{1}},
		"empty action":            {ActionID: "x", Payload: []byte{1}},
	} {
		if err := ValidateEnvelope(env); err == nil {
			t.Errorf("%s should be rejected", name)
		}
	}
}
