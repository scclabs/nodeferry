package contract

import (
	"fmt"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// Path 是节点现状的路。
//
// 三个取值沿用旧实现的名字（internal/move），因为它们是同一件事实的同一套叫法，
// 换个名字只会让两边的日志无法互相对照。
type Path string

const (
	// PathSource：节点当前属于另一套（源）集群，需要开窗口搬走。
	PathSource Path = "source"
	// PathNoSource：节点上没有"别人的完整身份"，可以直接向前走。
	PathNoSource Path = "no-source"
	// PathVerifyOnly：节点已经是目标集群的完整成员，只需验收（纯只读）。
	PathVerifyOnly Path = "verify-only"
	// PathAmbiguous：不能自动判定。两种情况都会落到这里——带着完整集群身份但 CA 不在注册表里
	// （位置不明），或注册表里有多套集群给出同一个 CA（配置错误）。
	//
	// 这种节点必须**跳过并留痕**，不许猜一条路走：猜"无源"会去清一台正活在别处的机器的身份，
	// 猜"有源"会去删一个其实不属于源集群的节点记录。两种猜错都比停下来贵得多。
	PathAmbiguous Path = "ambiguous"
)

// LocateResult 是定位结论：走哪条路、下一步做什么、为什么。
type LocateResult struct {
	Path Path
	// NextAction 是"下一步该下发什么动作"；PathAmbiguous 时为空（没有该下发的动作）。
	NextAction Action
	// Reason 是给操作者看的一句话，可以直接照抄进日志与报告。
	Reason string
}

// Locate 是 hub 与 agent 共用的**纯函数**（contract-actions.md §5）：只吃节点事实、
// 集群注册表与目标集群，不算任何别的东西。
//
// 为什么必须是纯函数、而且只有一份：
//   - hub 在下发动作之前要判断"该不该开窗口"，agent 在动手之前要判断"该往哪走"。
//     这两处如果各写一份，迟早会不一致——而它们不一致的那一次，就是节点停在中间状态的那一次。
//     （本仓库为此付过学费：判据曾经同时存在于 Go 与节点上的 bash 脚本里。）
//   - 只读事实、不读"上次跑到哪一步"，所以 agent 重启、hub 重启都不影响结论。
//
// facts 里的判据只有三条：CA 指纹（节点实际信任谁）、kubelet.conf 是否存在（身份写完了没有）、
// 代理 upstream 指向哪（窗口关了没有）。三条都能从节点上重新读出来。
func Locate(facts nodefacts.Facts, reg *registry.Registry, to registry.Cluster) LocateResult {
	// 一、已是目标集群的完整成员：只做验收。
	// 必须先判这一条——它同时满足"有 CA"与"有 kubelet.conf"，晚判就会被当成有源节点拆一遍。
	//
	// "完整"要**含客户端证书**：kubelet.conf 只是指针，它指向的 /var/lib/kubelet/pki/
	// kubelet-client-current.pem 才是身份本身。只看 kubelet.conf 会把"kubeadm 跑到一半"
	// 的节点判成完整成员（真机 2026-11-14：kubelet.conf 在、客户端证书不在、kubelet
	// 起不来刷 NRestarts），于是决策拍把 join 裁掉、只剩只读验收——而验收只会失败，
	// 节点停在半途且**没有任何动作能把它修回来**（join 自己的幂等判据一直要求两样齐，
	// 两边判据必须落在同一个量上，见 agent/actions/join.go 的 identityComplete）。
	//
	// 判据取 facts.ClientCertCN（它正是从那个文件读的，与 join / verify 用的是同一个量），
	// 但留一个"kubelet 在跑"的出口：kubelet 能起来就说明它已经加载成功了一份客户端身份，
	// 这时哪怕证书文件读不到，也不该因为一条读不到的判据去给一台健康机器开窗口（判成"不完整"
	// 会走 cutover——那是破坏性的）。两类误判的代价不对称，所以这里偏向保守。
	completeIdentity := facts.ClientCertCN != "" || facts.KubeletState == "active"
	if facts.KubeletConf && facts.CAFingerprint == to.CAFingerprint && completeIdentity {
		// 例外：本地还留着窗口凭据（上一次 join 没走到收尾）。
		//
		// 这时**必须**再跑一次 join，但它的用途只剩收尾：join 见 kubelet.conf 已存在就不碰
		// kubeadm，只做"改 server + 重启 kubelet + 删本地凭据"。不保留这一步的话，
		// delete 凭据永远不会发生——真机 2026-11-14 就是这样把明文 bootstrap token 留在了节点上。
		if facts.JoinSpecPresent {
			return LocateResult{
				Path:       PathVerifyOnly,
				NextAction: ActionJoin,
				Reason: fmt.Sprintf("node is already a complete member of target cluster %s, but local window credentials remain: %s only runs wrap-up (change server, restart kubelet, delete credentials) and does not touch cluster identity",
					to.Name, ActionJoin),
			}
		}
		return LocateResult{
			Path:       PathVerifyOnly,
			NextAction: ActionVerify,
			Reason:     fmt.Sprintf("node is already a complete member of target cluster %s: acceptance only (strictly read-only)", to.Name),
		}
	}

	// 二、干净节点：没有 CA、也没有 kubelet.conf。
	if facts.CAFingerprint == "" && !facts.KubeletConf {
		if ProxyPointsTo(facts.ProxyUpstreams, to) {
			// 代理指向目标只是"窗口开着"的一半条件：另一半是**窗口凭据还在本地**。
			// 凭据不在时（reset 之后、或上一次 cutover 没把凭据写下去）绝不能只说“接着做完 join”：
			// join 的凭据正是 cutover 写下去的那一份，少了它就无从下手。2026-11-14 真机就撞上这个：
			// reset 过的节点代理仍指向目标集群，决策拍把 cutover 裁掉，join 只能报
			// “节点没收到过 cutover 下发的凭据”，整条流水线停在原地。
			if !facts.JoinSpecPresent {
				return LocateResult{
					Path:       PathNoSource,
					NextAction: ActionCutover,
					Reason: fmt.Sprintf("node has no cluster identity and the proxy already points to the target (%s), but there are no local window credentials: "+
						"the window must be reopened to obtain credentials, otherwise %s cannot proceed", to.Name, ActionJoin),
				}
			}
			return LocateResult{
				Path:       PathNoSource,
				NextAction: ActionJoin,
				Reason:     "node has no cluster identity, the proxy already points to the target control plane, window credentials are local: the last attempt was interrupted inside the window, continue and finish join",
			}
		}
		return LocateResult{
			Path:       PathNoSource,
			NextAction: ActionCutover,
			Reason:     fmt.Sprintf("node has no cluster identity: take the no-source path (%s → repoint proxy → %s)", ActionPrep, ActionJoin),
		}
	}

	// 三、有目标集群的 CA 但没有**完整**身份：join 半途而废（kubeadm 先落 PKI 再写 kubelet.conf，
	// 客户端证书还要等 kubelet 自举完才出现）。两种半途形态都落在这里：
	// ① 有 CA 无 kubelet.conf；② kubelet.conf 在但客户端证书不在（kubeadm 起 kubelet 失败，
	// 真机 2026-11-14）。两者的处置一样：向前走完 join（join 见身份不齐会重跑一次 kubeadm）。
	// 判据只看"是不是目标的 CA"，不看注册表里还有谁——否则目标集群的 CA 会在别处被认成"源集群"。
	if facts.CAFingerprint == to.CAFingerprint {
		// 代理改指发生在 join 之前（contract-actions.md §2.3），所以「有目标的 CA、没有 kubelet.conf」
		// 有两种中间态，凭代理指向区分；两种都只能向前走。
		if ProxyPointsTo(facts.ProxyUpstreams, to) {
			return LocateResult{
				Path:       PathNoSource,
				NextAction: ActionJoin,
				Reason: fmt.Sprintf("node has the CA of target cluster %s, identity incomplete (no kubelet.conf or missing client certificate), and the proxy already points to the target: finish join",
					to.Name),
			}
		}
		return LocateResult{
			Path:       PathNoSource,
			NextAction: ActionCutover,
			Reason: fmt.Sprintf("node has the CA of target cluster %s, identity incomplete (no kubelet.conf or missing client certificate), proxy not yet repointed: finish the rest of the repoint inside the window, then join",
				to.Name),
		}
	}

	// 四、带着身份但不属于目标：按 CA 在注册表里找它的归属。
	var owners []string
	for _, c := range reg.All() {
		if c.CAFingerprint == facts.CAFingerprint {
			owners = append(owners, c.Name)
		}
	}
	switch len(owners) {
	case 0:
		if facts.KubeletConf {
			// 完整身份 + 不认识的 CA = 这台机器正活在别处，但注册表不知道是谁。停。
			return LocateResult{
				Path:   PathAmbiguous,
				Reason: fmt.Sprintf("node carries a complete cluster identity (CA %s), but that CA is not in the registry: cannot determine its owner, needs manual confirmation before moving (skipped this time and recorded)", shortHash(facts.CAFingerprint)),
			}
		}
		// 只有 CA、没有 kubelet.conf：上一次尝试的残留，清掉重做即可（不是"别人的完整身份"）。
		if ProxyPointsTo(facts.ProxyUpstreams, to) {
			return LocateResult{
				Path:       PathNoSource,
				NextAction: ActionJoin,
				Reason: fmt.Sprintf("node has only leftovers of a previous attempt (CA %s but no kubelet.conf), proxy already points to the target: continue and finish join",
					shortHash(facts.CAFingerprint)),
			}
		}
		return LocateResult{
			Path:       PathNoSource,
			NextAction: ActionCutover,
			Reason: fmt.Sprintf("node has only leftovers of a previous attempt (CA %s but no kubelet.conf): clean up and redo (%s → repoint proxy → %s)",
				shortHash(facts.CAFingerprint), ActionPrep, ActionJoin),
		}
	case 1:
		return LocateResult{
			Path:       PathSource,
			NextAction: ActionCutover,
			Reason:     fmt.Sprintf("node currently belongs to source cluster %s: this run opens a window (%s → %s)", owners[0], ActionCutover, ActionJoin),
		}
	default:
		// 注册表已保证 CA 不重复（registry.New 会拒绝），这里是防御性分支：
		// 真出现两套集群共用 CA，任何"选一个"的判断都是错的。
		return LocateResult{
			Path:   PathAmbiguous,
			Reason: fmt.Sprintf("multiple clusters in the registry (%s) have a CA matching the node: misconfiguration, fix the registry first (skipped this time and recorded)", strings.Join(owners, ", ")),
		}
	}
}

// ProxyPointsTo 判断节点上的 nginx-proxy 是否已经指向目标集群的控制面。
//
// 判据是"集合完全一致"（registry.Cluster.ControlPlanes 的注释就是这么定义的）：
// 只要求"包含目标"，就会把"还指着一个别的集群"当成已完成——那正是不可逆窗口里最贵的错。
func ProxyPointsTo(upstreams []string, to registry.Cluster) bool {
	want := to.ControlPlanes
	if len(want) == 0 {
		if to.APIServer == "" {
			return false
		}
		want = []string{hostOnly(to.APIServer)}
	}
	if len(upstreams) == 0 {
		return false
	}
	got := make(map[string]bool, len(upstreams))
	for _, ip := range upstreams {
		got[ip] = true
	}
	if len(got) != len(want) {
		return false
	}
	for _, ip := range want {
		if !got[ip] {
			return false
		}
	}
	return true
}

// hostOnly 去掉 host:port 里的端口（upstream 列表里存的是纯地址）。
func hostOnly(s string) string {
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	if i := strings.IndexByte(s, ':'); i >= 0 {
		return s[:i]
	}
	return s
}

// shortHash 把长指纹截短，便于日志里人眼核对。
func shortHash(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12] + "…"
}
