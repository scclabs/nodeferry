package hub

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/registry"
)

// 本文件管**窗口内的凭据**：目标集群的引导 token 由 hub 现场签发，
// 同批次复用一张，批次结束就删。
//
// 三条硬约束（都来自契约）：
//
//  1. token 只随 `cutover` 下发（§2.3、§3），存活范围是"窗口内 + 节点本地 0600 文件"；
//  2. token **不得**出现在 `JoinResult`、日志、错误信息里（§2.4）；
//  3. 批次内每台机器用同一张 token（§2.2 的"每批次每个目标集群一次"同源）——
//     一台一张 token 会在目标集群留下 N 条 Secret，而它们全都只活几分钟。

// batchCreds 是**本批次**的窗口凭据：懒签发、整批同一张。
//
// 为什么要有它而不是每次现签：`cutover` 里带的那张 token 必须是**整批同一张**，
// 否则"批次结束删 token"就没有一个确定的对象可删（删 N 张里漏一张就是一条长期有效的
// 准入凭据）。它也让同一批次的多台机器不需要各签一次。
//
// 它是**每批次一个对象**（挂在 batch 上），不是一个全局的"批次 → 凭据"表：
// 凭据的寿命就是批次的寿命，把寿命绑在对象上，就不存在"批次结束了但表里还留着"的状态。
type batchCreds struct {
	mu   sync.Mutex
	cred *issuedCred
}

type issuedCred struct {
	Cluster string
	TokenID string
	Spec    contract.JoinSpec
}

func newBatchCreds() *batchCreds { return &batchCreds{} }

// getOrIssue 取本批次已签发的凭据；没有就签发一张并记住。
//
// issue 只在第一次真正需要时执行；并发到达的多台机器里，先落地的胜出，
// 后到的把自己多签的那张交给 discard 删掉（**必须删**：否则它成了一条"没人记得、
// 但还活着"的准入凭据）。issue 失败不缓存：下一次调用可以重试，
// 而"把一次集群 API 抖动记成永久失败"会让整个批次再也起不来。
func (c *batchCreds) getOrIssue(issue func() (issuedCred, error), discard func(issuedCred)) (issuedCred, error) {
	c.mu.Lock()
	if c.cred != nil {
		got := *c.cred
		c.mu.Unlock()
		return got, nil
	}
	c.mu.Unlock()

	fresh, err := issue()
	if err != nil {
		return issuedCred{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cred != nil {
		if discard != nil {
			discard(fresh)
		}
		return *c.cred, nil
	}
	c.cred = &fresh
	return fresh, nil
}

// release 取走凭据（批次结束时调用，用于删 token）。第二次调用返回 false。
func (c *batchCreds) release() (issuedCred, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cred == nil {
		return issuedCred{}, false
	}
	got := *c.cred
	c.cred = nil
	return got, true
}

// issueJoinCred 在目标集群现签一张引导 token，并拼成 `JoinSpec`。
//
// description 里带上批次 ID：事后在 `kubectl get secret -n kube-system` 里
// 能一眼看出"这条残留是哪一批留下的"。**这里不能打印 token 本身。**
func (s *Server) issueJoinCred(ctx context.Context, batchID string, to registry.Cluster, cli clusterTokenWriter) (issuedCred, error) {
	tok, err := cli.CreateBootstrapToken(ctx, joinTokenTTL,
		fmt.Sprintf("nodeferry batch %s: joining node to cluster %s (deleted after use)", batchID, to.Name))
	if err != nil {
		return issuedCred{}, err
	}
	spec, err := joinSpecFor(to, tok, cli.CACertPEM())
	if err != nil {
		// 拼不出完整的 JoinSpec 就把刚签的 token 删掉：留着它没有任何用处，
		// 只会在目标集群里多一条活着的准入凭据。
		if delErr := cli.DeleteBootstrapToken(ctx, tok.ID); delErr != nil {
			s.log.Warn("failed to delete token while reclaiming a half-written credential", "cluster", to.Name, "token_id", tok.ID, "err", delErr)
		}
		return issuedCred{}, err
	}
	return issuedCred{Cluster: to.Name, TokenID: tok.ID, Spec: spec}, nil
}

// releaseJoinCred 删掉批次签发的 token（窗口关闭后的清理）。
//
// 尽力而为：删不掉只记 Warn，不改批次结果——批次的结果由节点的动作决定，
// 不该因为"清理失败"被翻成失败。但残留必须留痕（会有一条 Secret 活到 TTL 到期）。
func (s *Server) releaseJoinCred(ctx context.Context, c issuedCred) {
	if strings.TrimSpace(c.TokenID) == "" {
		return
	}
	// 走与签发**同一个接缝**：签发用 s.tokenWriter，回收也必须用它——两条路各取各的客户端
	// 会出现"签得了、删不掉"（例如签发走了替身/缓存、回收却去读 kubeconfig），
	// 而残留的 token 是一条活着的准入凭据。
	cli, err := s.tokenWriter(c.Cluster)
	if err != nil {
		s.log.Warn("after batch end, reclaiming bootstrap token: no cluster client available (it lives until TTL expiry)",
			"cluster", c.Cluster, "token_id", c.TokenID, "err", err)
		return
	}
	if err := cli.DeleteBootstrapToken(ctx, c.TokenID); err != nil {
		s.log.Warn("after batch end, failed to reclaim bootstrap token (it lives until TTL expiry)", "cluster", c.Cluster, "token_id", c.TokenID, "err", err)
	}
}

// joinSpecSummary 是给日志/审计用的 JoinSpec 摘要：**永远不含 token**。
//
// 单独写一个函数而不是"记得别打印"：凭据泄露最常见的方式不是有人故意打印它，
// 而是有人为了排障顺手 `log.Info("凭据", "spec", spec)`。这里只暴露可以安全暴露的字段。
func joinSpecSummary(spec contract.JoinSpec) string {
	// CA PEM 只报"带没带、多大"：它是公开材料，但把一整份 PEM 塞进每一条 cutover 日志没有意义
	//（排障要问的是"这份自愈材料有没有下发"，不是它的内容）。
	ca := "none"
	if n := len(spec.CACertPEM); n > 0 {
		ca = fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("url=%s caCertHash=%s serverOverride=%s caCertPem=%s token=<redacted>",
		spec.URL, spec.CACertHash, spec.ServerOverride, ca)
}
