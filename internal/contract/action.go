package contract

import (
	"fmt"
	"strings"

	"github.com/scclabs/nodeferry/internal/wire"
)

// Action 是动作白名单里的一个动作（docs/contracts/contract-actions.md §2）。
//
// 用字符串而不是 proto 枚举：日志、报告、CLI 都要直接可读（"prep" 而不是 "PREP"）。
// 与线格式的对应只在 wireAction / actionFromWire 两处，且 action_test.go 会断言
// 映射表覆盖线格式里的每一个取值——加了动作忘了改这里会红。
type Action string

// 白名单。顺序与 docs/contracts/contract-actions.md §2 一致。
const (
	ActionFacts   Action = "facts"
	ActionPrep    Action = "prep"
	ActionCutover Action = "cutover"
	ActionJoin    Action = "join"
	ActionVerify  Action = "verify"
	ActionReset   Action = "reset"
)

// AllActions 是白名单的全部动作（顺序即契约里的顺序）。
var AllActions = []Action{
	ActionFacts,
	ActionPrep,
	ActionCutover,
	ActionJoin,
	ActionVerify,
	ActionReset,
}

// String 让日志里出现的就是契约里的名字。
func (a Action) String() string { return string(a) }

// Valid 表示这是不是白名单内的动作。空值与未知名一律不合法——不认识就不做。
func (a Action) Valid() bool {
	for _, x := range AllActions {
		if x == a {
			return true
		}
	}
	return false
}

// Destructive 表示该动作是否产生破坏性副作用。
//
// 依据 docs/contracts/contract-actions.md §2 与 contract-identity-protocol.md §3.4：
// cutover / join / reset 是破坏性的，**同一节点同一时刻最多一个**；facts / verify 是只读的，
// 可以与破坏性动作并行。prep 会改节点（写配置、重启 containerd）但可重复、可回退，
// 按契约不计入破坏性动作（见计划 §2）。
func (a Action) Destructive() bool {
	switch a {
	case ActionCutover, ActionJoin, ActionReset:
		return true
	default:
		return false
	}
}

// IdentityChanging 表示这个动作会不会改写节点上的**集群身份**。
//
// 为什么需要它：归属判据（contract.DeriveMembership）读的是节点上的 CA 指纹 / kubelet.conf /
// 客户端证书 / 代理指向 / 窗口凭据，而 cutover（清身份）、join（装新身份）、reset（清场）会改
// 这些量。改完之后 hub 手里那份身份摘要就过期了，必须由节点重新声明一次（见 agent 的 ReportIdentity）。
//
// 今天它的取值域与 Destructive() 相同，但它们是**两条判据**：一条回答"能不能与别的动作并行下发"，
// 另一条回答"hub 的归属快照会不会因此过期"。将来新增动作时各自判断，不要互相代替。
func (a Action) IdentityChanging() bool {
	switch a {
	case ActionCutover, ActionJoin, ActionReset:
		return true
	default:
		return false
	}
}

// ParseAction 解析配置或命令行里的动作名。只接受契约里的名字，不做大小写或别名宽容——
// 宽容会让"写错了但看起来生效了"变成常态，而这类动作一旦下发是不可逆的。
func ParseAction(s string) (Action, error) {
	a := Action(s)
	if !a.Valid() {
		return "", fmt.Errorf("unknown action %q: actions must come from the allowlist (%s)", s, actionList())
	}
	return a, nil
}

// actionList 供错误信息使用（"能做什么"要能直接照抄）。
func actionList() string {
	names := make([]string, 0, len(AllActions))
	for _, a := range AllActions {
		names = append(names, string(a))
	}
	return strings.Join(names, " / ")
}

// wireActionNames 是线格式枚举 → 白名单动作的唯一映射表。
var wireActionNames = map[wire.Action]Action{
	wire.Action_FACTS:   ActionFacts,
	wire.Action_PREP:    ActionPrep,
	wire.Action_CUTOVER: ActionCutover,
	wire.Action_JOIN:    ActionJoin,
	wire.Action_VERIFY:  ActionVerify,
	wire.Action_RESET:   ActionReset,
}

// wireAction 返回线格式里的枚举值。未白名单的动作一律拒绝，不猜。
func (a Action) wireAction() (wire.Action, error) {
	for w, name := range wireActionNames {
		if name == a {
			return w, nil
		}
	}
	return wire.Action_UNSPECIFIED, fmt.Errorf("action %q is not in the allowlist (%s)", a, actionList())
}

// ActionFromWire 是 actionFromWire 的导出形态：提交面（move → hub）也要把请求里的
// 动作枚举翻成白名单动作，而那条链路在 internal/hub 里。
//
// 为什么导出而不是让 hub 自己写一张表：映射表是**契约的一部分**（枚举 ↔ 白名单），
// 两份表迟早会有一份漏掉新增动作——而"漏掉"的表现是那个动作被静默拒绝或静默放行。
func ActionFromWire(w wire.Action) (Action, error) { return actionFromWire(w) }

// actionFromWire 把线格式的枚举值翻译成白名单动作；UNSPECIFIED 与未知名都拒绝。
func actionFromWire(w wire.Action) (Action, error) {
	if a, ok := wireActionNames[w]; ok {
		return a, nil
	}
	return "", fmt.Errorf("action %s in wire format is not in the allowlist", w)
}
