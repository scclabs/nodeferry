package hub

import (
	"context"
	"fmt"
	"time"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/registry"
)

// 本文件把"批次 + 注册表"装成 `cutover` / `join` / `verify` 的参数（契约 §2.3–§2.5），
// 并在装配 `cutover` 时**现场签发**引导 token（窗口凭据，见 windowcreds.go）。
//
// 三个动作的凭据策略是刻意不同的：
//
//   - `cutover`：带上 `JoinSpec`（窗口内唯一一次把凭据交给节点的方式，契约 §3）；
//   - `join`：**同一批次里跟在 cutover 后面时不带凭据**——节点本地那份 0600 的
//     `join-spec.json` 就是凭据来源（契约 §2.4 的 `joinResolveSpec`：hub 下发的
//     spec 里没有任何字段非空时，agent 回落到本地文件）。少传一次 = 少一份在网络上
//     与日志里出现的机会。只有"单独下发 join"（批次里没有 cutover）才现场补发一张。
//   - `verify`：不带凭据，只带**期望值**（CA 指纹 + 节点本地 API 入口）。

// clusterOf 取注册表里的集群描述；取不到时给出"该怎么办"。
func (s *Server) clusterOf(name string, role string) (registry.Cluster, error) {
	c, err := s.reg.Get(name)
	if err != nil {
		return registry.Cluster{}, fmt.Errorf("the %s cluster %q in the batch is not in the registry: %w; "+
			"first register it with `nodeferry config init <kubeconfig>` (the hub only recognizes cluster names in the registry)", role, name, err)
	}
	return c, nil
}

// cutoverArgs 是 `cutover` 的参数：目标集群引用 + 源集群 API 主机 + 窗口凭据。
func (s *Server) cutoverArgs(ctx context.Context, b *batch) (contract.CutoverArgs, error) {
	to, err := s.clusterOf(b.spec.ToCluster, "target")
	if err != nil {
		return contract.CutoverArgs{}, err
	}
	// 源集群**可以不在注册表里**（例如它已经从登记里摘掉、只剩一台机器还指着它）：
	// 这时 OldCP 给空串，agent 侧的门禁会把它当作不阻断的形态偏离（gate 的口径：
	// 拿不到源 API 主机不等于不合格），而不是让整批卡在"注册表缺一项"上。
	from, fromOK := s.registryGet(b.spec.FromCluster)

	cli, err := s.tokenWriter(to.Name)
	if err != nil {
		return contract.CutoverArgs{}, fmt.Errorf("failed to assemble cutover arguments: %w", err)
	}
	cred, err := s.issueWindowCred(ctx, b, to, cli)
	if err != nil {
		return contract.CutoverArgs{}, err
	}
	s.log.Info("window credentials ready", "batchId", b.spec.ID, "cluster", to.Name,
		"tokenId", cred.TokenID, "spec", joinSpecSummary(cred.Spec))
	return contract.CutoverArgs{
		To:    targetRefFor(to),
		OldCP: oldCPFor(from, fromOK),
		Join:  &cred.Spec,
	}, nil
}

// joinArgs 是 `join` 的参数：同批次有 cutover 时**不带凭据**（本地文件里已有），
// 否则现场补发一张（那是"重跑 join"的场景）。
// joinArgs 装配 join 的凭据。
//
// 凭据的来路只有两条，判据是"这一台**会不会跑 cutover**"：
//
//   - 会跑：凭据由 cutover 现场签发并落在节点本地（0600 的 join-spec.json），join 不带凭据；
//   - 不跑（批次里没有 cutover，**或决策拍把它裁掉了**）：hub 必须自己带一张新鲜的，
//     否则节点只会回"没收到过 cutover 下发的凭据"，整条流水线停在原地——2026-11-14 真机
//     就是这样：reset 过的节点代理仍指向目标，决策拍判定"窗口已开、接着做完 join"并裁掉
//     cutover，而本地那份凭据早被 reset 清掉了。
//
// "批次里有 cutover"不等于"这一台会跑 cutover"：裁剪是逐台的。谁决定裁掉 cutover，
// 谁就得把 join 需要的凭据补上——决策与供给必须是同一个人的事。
func (s *Server) joinArgs(ctx context.Context, b *batch, d *decision) (contract.JoinArgs, error) {
	// 先核对目标集群里的同名 Node 对象：kubeadm 只看"同名且在 Ready"，到了节点上再补救就晚了
	//（`kubelet-start` 会直接拒绝这次 join）。判据见 nodeprune.go。
	if err := s.pruneTargetNodeBeforeJoin(ctx, b, d); err != nil {
		return contract.JoinArgs{}, err
	}
	if _, dropped := d.dropped(contract.ActionCutover); !dropped {
		for _, a := range b.spec.Actions {
			if a == contract.ActionCutover {
				return contract.JoinArgs{}, nil
			}
		}
	}
	to, err := s.clusterOf(b.spec.ToCluster, "target")
	if err != nil {
		return contract.JoinArgs{}, err
	}
	cli, err := s.tokenWriter(to.Name)
	if err != nil {
		return contract.JoinArgs{}, fmt.Errorf("failed to assemble join arguments: %w", err)
	}
	cred, err := s.issueWindowCred(ctx, b, to, cli)
	if err != nil {
		return contract.JoinArgs{}, err
	}
	s.log.Info("join carries its own credentials (no cutover on this node): issuing window credentials on site", "batchId", b.spec.ID, "cluster", to.Name,
		"tokenId", cred.TokenID, "spec", joinSpecSummary(cred.Spec))
	return contract.JoinArgs{Spec: cred.Spec}, nil
}

// verifyArgs 是 `verify` 的参数：只带期望值。
func (s *Server) verifyArgs(b *batch) (contract.VerifyArgs, error) {
	to, err := s.clusterOf(b.spec.ToCluster, "target")
	if err != nil {
		return contract.VerifyArgs{}, err
	}
	return verifyArgsFor(to), nil
}

// resetArgs 是 `reset` 的参数：按契约 §2.6，目标集合留空 = 按节点本地事实清理全部身份。
//
// hub **不替调用方填目标集合**：清哪些东西是"节点自己知道什么"的函数，
// 执行机上的清单不应该、也没法决定这件事。因此这里只放行"全清"，并留一条 Warn——
// reset 不在默认流水线里，能走到这里就说明调用方显式点名要它。
func (s *Server) resetArgs(b *batch) contract.ResetArgs {
	s.log.Warn("batch contains reset: wiping all identity from node-local facts (irreversible, not in the default pipeline)",
		"batchId", b.spec.ID, "nodes", len(b.spec.Nodes))
	return contract.ResetArgs{}
}

// registryGet 是"取得到就取"的包装（源集群缺失不算错，见 cutoverArgs 的注释）。
func (s *Server) registryGet(name string) (registry.Cluster, bool) {
	c, err := s.reg.Get(name)
	if err != nil {
		return registry.Cluster{}, false
	}
	return c, true
}

// issueWindowCred 是"本批次要一张窗口凭据"的唯一入口（同批次复用、懒签发）。
//
// discard 交给批次凭据自己处理多签的那张：这里只负责"用同一个集群客户端把它删掉"。
func (s *Server) issueWindowCred(ctx context.Context, b *batch, to registry.Cluster, cli clusterTokenWriter) (issuedCred, error) {
	return b.creds.getOrIssue(
		func() (issuedCred, error) { return s.issueJoinCred(ctx, b.spec.ID, to, cli) },
		func(extra issuedCred) {
			if err := cli.DeleteBootstrapToken(ctx, extra.TokenID); err != nil {
				s.log.Warn("failed to delete extra bootstrap token (it lives until TTL expiry)",
					"cluster", extra.Cluster, "tokenId", extra.TokenID, "err", err)
			}
		},
	)
}

// clusterTokenWriter 是"签发/删除引导 token + 交出目标集群 CA"这一组能力（便于单测替身）。
//
// CA 也走这个接缝，是因为它俩同源：都来自目标集群那份**登记凭据**（kubeconfig）。分两个接缝取，
// 就会出现"token 来自 A、CA 来自 B"的组合——正常路径上等价，出事时却没人说得清用了谁的凭据。
type clusterTokenWriter interface {
	CreateBootstrapToken(ctx context.Context, ttl time.Duration, description string) (cluster.BootstrapToken, error)
	DeleteBootstrapToken(ctx context.Context, id string) error
	// CACertPEM 是目标集群 CA 证书的 PEM（公开材料）。
	CACertPEM() []byte
}
