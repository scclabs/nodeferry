package contract

import (
	"fmt"

	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是领域值类型 ↔ 线格式的双向搬运。规则只有一条：**只搬字段，不做判断**。
// 任何"顺便修正一下"的逻辑都会让两端对同一份数据有两种理解，而这里的每一处不一致
// 都由 convert_parity_test.go 的反射断言负责抓出来（字段少了、名字对不上、类型不相容都会红）。

func envelopeToWire(e Envelope) (*wire.Envelope, error) {
	wa, err := e.Action.wireAction()
	if err != nil {
		return nil, err
	}
	return &wire.Envelope{ActionId: e.ActionID, Action: wa, Payload: e.Payload, Error: e.Error}, nil
}

func envelopeFromWire(w *wire.Envelope) (Envelope, error) {
	if w == nil {
		return Envelope{}, fmt.Errorf("envelope is empty")
	}
	a, err := actionFromWire(w.Action)
	if err != nil {
		return Envelope{}, err
	}
	return Envelope{ActionID: w.ActionId, Action: a, Payload: w.Payload, Error: w.Error}, nil
}

func runtimeConfigToWire(r *RuntimeConfig) *wire.RuntimeConfig {
	if r == nil {
		return nil
	}
	return &wire.RuntimeConfig{ConfigToml: r.ConfigTOML, CertsD: r.CertsD}
}

func runtimeConfigFromWire(w *wire.RuntimeConfig) *RuntimeConfig {
	if w == nil {
		return nil
	}
	return &RuntimeConfig{ConfigTOML: w.ConfigToml, CertsD: w.CertsD}
}

func prepArgsToWire(a PrepArgs) *wire.PrepArgs {
	return &wire.PrepArgs{Runtime: runtimeConfigToWire(a.Runtime)}
}

func prepArgsFromWire(w *wire.PrepArgs) PrepArgs {
	return PrepArgs{Runtime: runtimeConfigFromWire(w.GetRuntime())}
}

func prepResultToWire(r PrepResult) *wire.PrepResult {
	return &wire.PrepResult{Applied: r.Applied, Skipped: r.Skipped, ContainerdRestarted: r.ContainerdRestarted}
}

func prepResultFromWire(w *wire.PrepResult) PrepResult {
	return PrepResult{Applied: w.GetApplied(), Skipped: w.GetSkipped(), ContainerdRestarted: w.GetContainerdRestarted()}
}

func targetRefToWire(t TargetRef) *wire.TargetRef {
	return &wire.TargetRef{
		Name:          t.Name,
		ApiServer:     t.APIServer,
		CaFingerprint: t.CAFingerprint,
		ControlPlanes: append([]string(nil), t.ControlPlanes...),
	}
}

func targetRefFromWire(w *wire.TargetRef) TargetRef {
	if w == nil {
		return TargetRef{}
	}
	return TargetRef{
		Name:          w.GetName(),
		APIServer:     w.GetApiServer(),
		CAFingerprint: w.GetCaFingerprint(),
		ControlPlanes: append([]string(nil), w.GetControlPlanes()...),
	}
}

func joinSpecToWire(j *JoinSpec) *wire.JoinSpec {
	if j == nil {
		return nil
	}
	return &wire.JoinSpec{Url: j.URL, Token: j.Token, CaCertHash: j.CACertHash, ServerOverride: j.ServerOverride,
		CaCertPem: j.CACertPEM}
}

func joinSpecFromWire(w *wire.JoinSpec) *JoinSpec {
	if w == nil {
		return nil
	}
	return &JoinSpec{URL: w.GetUrl(), Token: w.GetToken(), CACertHash: w.GetCaCertHash(), ServerOverride: w.GetServerOverride(),
		CACertPEM: w.GetCaCertPem()}
}

func cutoverArgsToWire(a CutoverArgs) *wire.CutoverArgs {
	return &wire.CutoverArgs{To: targetRefToWire(a.To), OldCp: a.OldCP, Join: joinSpecToWire(a.Join)}
}

func cutoverArgsFromWire(w *wire.CutoverArgs) CutoverArgs {
	return CutoverArgs{To: targetRefFromWire(w.GetTo()), OldCP: w.GetOldCp(), Join: joinSpecFromWire(w.GetJoin())}
}

func cutoverResultToWire(r CutoverResult) *wire.CutoverResult {
	return &wire.CutoverResult{OldIdentityRemoved: r.OldIdentityRemoved, ProxyRepointed: r.ProxyRepointed}
}

func cutoverResultFromWire(w *wire.CutoverResult) CutoverResult {
	return CutoverResult{OldIdentityRemoved: w.GetOldIdentityRemoved(), ProxyRepointed: w.GetProxyRepointed()}
}

func joinArgsToWire(a JoinArgs) *wire.JoinArgs {
	return &wire.JoinArgs{Spec: joinSpecToWire(&a.Spec)}
}

func joinArgsFromWire(w *wire.JoinArgs) JoinArgs {
	v := joinSpecFromWire(w.GetSpec())
	if v == nil {
		return JoinArgs{}
	}
	return JoinArgs{Spec: *v}
}

func joinResultToWire(r JoinResult) *wire.JoinResult {
	return &wire.JoinResult{KubeletConfGenerated: r.KubeletConfGenerated, NodeRegistered: r.NodeRegistered}
}

func joinResultFromWire(w *wire.JoinResult) JoinResult {
	return JoinResult{KubeletConfGenerated: w.GetKubeletConfGenerated(), NodeRegistered: w.GetNodeRegistered()}
}

func verifyExpectToWire(e VerifyExpect) *wire.VerifyExpect {
	return &wire.VerifyExpect{CaFingerprint: e.CAFingerprint, ApiServer: e.APIServer}
}

func verifyExpectFromWire(w *wire.VerifyExpect) VerifyExpect {
	if w == nil {
		return VerifyExpect{}
	}
	return VerifyExpect{CAFingerprint: w.GetCaFingerprint(), APIServer: w.GetApiServer()}
}

func checkResultToWire(c CheckResult) *wire.CheckResult {
	return &wire.CheckResult{Name: c.Name, Ok: c.OK, Detail: c.Detail}
}

func checkResultFromWire(w *wire.CheckResult) CheckResult {
	if w == nil {
		return CheckResult{}
	}
	return CheckResult{Name: w.GetName(), OK: w.GetOk(), Detail: w.GetDetail()}
}

func checkResultsToWire(cs []CheckResult) []*wire.CheckResult {
	if cs == nil {
		return nil
	}
	out := make([]*wire.CheckResult, 0, len(cs))
	for _, c := range cs {
		out = append(out, checkResultToWire(c))
	}
	return out
}

func checkResultsFromWire(ws []*wire.CheckResult) []CheckResult {
	if ws == nil {
		return nil
	}
	out := make([]CheckResult, 0, len(ws))
	for _, w := range ws {
		out = append(out, checkResultFromWire(w))
	}
	return out
}

func verifyArgsToWire(a VerifyArgs) *wire.VerifyArgs {
	return &wire.VerifyArgs{Expect: verifyExpectToWire(a.Expect), PullImages: a.PullImages}
}

func verifyArgsFromWire(w *wire.VerifyArgs) VerifyArgs {
	return VerifyArgs{Expect: verifyExpectFromWire(w.GetExpect()), PullImages: w.GetPullImages()}
}

func verifyResultToWire(r VerifyResult) *wire.VerifyResult {
	return &wire.VerifyResult{Checks: checkResultsToWire(r.Checks)}
}

func verifyResultFromWire(w *wire.VerifyResult) VerifyResult {
	return VerifyResult{Checks: checkResultsFromWire(w.GetChecks())}
}

func resetArgsToWire(a ResetArgs) *wire.ResetArgs {
	return &wire.ResetArgs{Targets: a.Targets}
}

func resetArgsFromWire(w *wire.ResetArgs) ResetArgs {
	return ResetArgs{Targets: w.GetTargets()}
}

func resetResultToWire(r ResetResult) *wire.ResetResult {
	return &wire.ResetResult{Removed: r.Removed, Remaining: r.Remaining}
}

func resetResultFromWire(w *wire.ResetResult) ResetResult {
	return ResetResult{Removed: w.GetRemoved(), Remaining: w.GetRemaining()}
}
