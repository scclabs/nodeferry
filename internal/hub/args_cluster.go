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
		return registry.Cluster{}, fmt.Errorf("批次里的%s集群 %q 不在注册表里：%w；"+
			"先 `nodeferry config init <kubeconfig>` 把它登记进来（hub 只认注册表里的集群名）", role, name, err)
	}
	return c, nil
}

// cutoverArgs 是 `cutover` 的参数：目标集群引用 + 源集群 API 主机 + 窗口凭据。
func (s *Server) cutoverArgs(ctx context.Context, b *batch) (contract.CutoverArgs, error) {
	to, err := s.clusterOf(b.spec.ToCluster, "目标")
	if err != nil {
		return contract.CutoverArgs{}, err
	}
	// 源集群**可以不在注册表里**（例如它已经从登记里摘掉、只剩一台机器还指着它）：
	// 这时 OldCP 给空串，agent 侧的门禁会把它当作不阻断的形态偏离（gate 的口径：
	// 拿不到源 API 主机不等于不合格），而不是让整批卡在"注册表缺一项"上。
	from, fromOK := s.registryGet(b.spec.FromCluster)

	cli, err := s.tokenWriter(to.Name)
	if err != nil {
		return contract.CutoverArgs{}, fmt.Errorf("装配 cutover 参数失败：%w", err)
	}
	cred, err := s.issueWindowCred(ctx, b, to, cli)
	if err != nil {
		return contract.CutoverArgs{}, err
	}
	s.log.Info("窗口凭据已就绪", "batchId", b.spec.ID, "cluster", to.Name,
		"tokenId", cred.TokenID, "spec", joinSpecSummary(cred.Spec))
	return contract.CutoverArgs{
		To:    targetRefFor(to),
		OldCP: oldCPFor(from, fromOK),
		Join:  &cred.Spec,
	}, nil
}

// joinArgs 是 `join` 的参数：同批次有 cutover 时**不带凭据**（本地文件里已有），
// 否则现场补发一张（那是"重跑 join"的场景）。
func (s *Server) joinArgs(ctx context.Context, b *batch) (contract.JoinArgs, error) {
	for _, a := range b.spec.Actions {
		if a == contract.ActionCutover {
			return contract.JoinArgs{}, nil
		}
	}
	to, err := s.clusterOf(b.spec.ToCluster, "目标")
	if err != nil {
		return contract.JoinArgs{}, err
	}
	cli, err := s.tokenWriter(to.Name)
	if err != nil {
		return contract.JoinArgs{}, fmt.Errorf("装配 join 参数失败：%w", err)
	}
	cred, err := s.issueWindowCred(ctx, b, to, cli)
	if err != nil {
		return contract.JoinArgs{}, err
	}
	s.log.Info("单独下发 join：现场补发窗口凭据", "batchId", b.spec.ID, "cluster", to.Name,
		"tokenId", cred.TokenID, "spec", joinSpecSummary(cred.Spec))
	return contract.JoinArgs{Spec: cred.Spec}, nil
}

// verifyArgs 是 `verify` 的参数：只带期望值。
func (s *Server) verifyArgs(b *batch) (contract.VerifyArgs, error) {
	to, err := s.clusterOf(b.spec.ToCluster, "目标")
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
	s.log.Warn("本批次含 reset：按节点本地事实清理全部身份（不可逆，且不在默认流水线内）",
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
				s.log.Warn("删除多签的那张引导 token 失败（它会活到 TTL 到期）",
					"cluster", extra.Cluster, "tokenId", extra.TokenID, "err", err)
			}
		},
	)
}

// clusterTokenWriter 是"签发/删除引导 token"这一个能力（便于单测替身）。
type clusterTokenWriter interface {
	CreateBootstrapToken(ctx context.Context, ttl time.Duration, description string) (cluster.BootstrapToken, error)
	DeleteBootstrapToken(ctx context.Context, id string) error
}
