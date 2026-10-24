package move

import (
	"context"
	"fmt"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// 节点"现在在哪儿"由工具自己判定，而不是让操作者先选命令、先报源集群。
//
// 依据只有一个：节点 /etc/kubernetes/ssl/ca.crt 的指纹。身份是唯一可信事实，
// 与集群注册表比对后只有三种结果，对应两条路径：
//
//	节点身份 == 目标集群        → 拒绝（已经在目标里，没什么可做）
//	节点身份 == 某个注册集群 S  → 有源路径（8 步：有快照、可 rollback 回 S）
//	节点身份 == 未注册 / 无身份 → 无源路径（6 步：没有快照与源集群摘除，也没有 rollback）
//
// 于是 `--from` 从"必填"降级为"断言"：写了就要求与节点实际身份一致，不一致直接拒绝——
// 这恰好防住"复制粘贴/续跑时敲错源集群"这类真实故障，而不再是用户的负担。

// locateResult 是归属判定的结果。
type locateResult struct {
	Source   *registry.Cluster // 非 nil：走有源路径，源集群为它
	NoSource bool              // true：节点当前不属于任何注册集群（或无身份）
}

// detectSource 是归属判定的全部逻辑（无 IO，便于穷举单测）。
//
// resuming 为真时放宽三处"中途状态"：detach 之后节点就没有身份了、join 之后身份已经是
// 目标集群的——续跑时这两者都是预期状态，不是错误。
func detectSource(nodeCA string, declared *registry.Cluster, to registry.Cluster, all []registry.Cluster, resuming bool) (locateResult, error) {
	if declared != nil {
		switch {
		case nodeCA == "":
			if resuming {
				return locateResult{Source: declared}, nil
			}
			return locateResult{}, fmt.Errorf("节点上没有 /etc/kubernetes/ssl/ca.crt（没有集群身份），不属于 --from %s；"+
				"如果这是一台待接入的节点，去掉 --from 即可（工具会按无源接入处理）", declared.Name)
		case nodeCA == to.CAFingerprint:
			if resuming {
				return locateResult{Source: declared}, nil
			}
			return locateResult{}, fmt.Errorf("节点已经在目标集群 %s 里，无需平移", to.Name)
		case nodeCA == declared.CAFingerprint:
			return locateResult{Source: declared}, nil
		}
		// 身份与声明的源集群不符：这是"敲错源集群"，必须拒绝而不是猜。
		others := clustersByCA(all, nodeCA, to.Name)
		switch len(others) {
		case 1:
			return locateResult{}, fmt.Errorf("节点实际属于集群 %s，而不是 --from 指定的 %s：请改用 --from %s，或去掉 --from 由工具判定",
				others[0].Name, declared.Name, others[0].Name)
		case 0:
			return locateResult{}, fmt.Errorf("节点的 CA 指纹（%s）不在集群注册表里：位置不明。"+
				"去掉 --from 按无源接入处理（节点上有旧身份时还需 --reset 归档清理）", short(nodeCA))
		default:
			return locateResult{}, fmt.Errorf("注册表里有 %d 个集群的 CA 与节点一致（%s）：无法判定，请显式指定 --from",
				len(others), short(nodeCA))
		}
	}

	switch {
	case nodeCA == "":
		return locateResult{NoSource: true}, nil
	case nodeCA == to.CAFingerprint:
		if resuming {
			// 无源作业续跑：join 已经完成，身份变成目标集群的是正常终态。
			return locateResult{NoSource: true}, nil
		}
		return locateResult{}, fmt.Errorf("节点已经在目标集群 %s 里，无需平移", to.Name)
	}
	matches := clustersByCA(all, nodeCA, to.Name)
	switch len(matches) {
	case 0:
		return locateResult{NoSource: true}, nil
	case 1:
		src := matches[0]
		return locateResult{Source: &src}, nil
	default:
		return locateResult{}, fmt.Errorf("注册表里有 %d 个集群的 CA 与节点一致（%s）：无法判定源集群，请显式指定 --from",
			len(matches), short(nodeCA))
	}
}

// clustersByCA 返回注册表里 CA 指纹与节点一致的集群（排除目标集群自己）。
//
// 排除目标是有意的：能走到这里说明节点身份 ≠ 目标 CA；但注册表里可能存在
// "同一套集群注册了两遍"（CA 相同、名字不同），这类重复必须暴露出来而不是随便挑一个。
func clustersByCA(all []registry.Cluster, ca, toName string) []registry.Cluster {
	var out []registry.Cluster
	for _, c := range all {
		if c.Name == toName {
			continue
		}
		if ca != "" && c.CAFingerprint == ca {
			out = append(out, c)
		}
	}
	return out
}

// nodeFacts 采集节点事实并缓存：resolve 阶段要读 CA 指纹做归属判定，
// preflight 还要用同一批事实，不能因此多一次 SSH 往返。
func (s *Session) nodeFacts(ctx context.Context) (nodefacts.Facts, error) {
	if s.facts != nil {
		return *s.facts, nil
	}
	f, err := nodefacts.Collect(ctx, s.SSH, s.NodeIP)
	if err != nil {
		return nodefacts.Facts{}, fmt.Errorf("无法采集节点 %s 的事实: %w", s.NodeIP, err)
	}
	s.facts = &f
	return f, nil
}

// resuming 表示这是一次续跑（台账已存在）。
func (s *Session) resuming() bool { return s.Job != nil && (s.Opts.Resume || s.Opts.JobID != "") }

// detectLocation 判定节点当前归属，并把结果落到 Session 上。
func (s *Session) detectLocation(ctx context.Context) error {
	f, err := s.nodeFacts(ctx)
	if err != nil {
		return err
	}
	var declared *registry.Cluster
	if s.Opts.From != "" {
		c, err := s.Reg.Get(s.Opts.From)
		if err != nil {
			return err
		}
		declared = &c
	}
	res, err := detectSource(f.CAFingerprint, declared, s.To, s.Reg.All(), false)
	if err != nil {
		return err
	}
	if res.NoSource {
		s.noSource = true
		s.Opts.From = ""
		s.Log.Warn("节点当前不属于任何已注册集群：按“无源接入”执行（没有身份快照与源集群摘除，也没有 rollback）",
			"node", s.label(), "ca", dashIfEmpty(short(f.CAFingerprint)))
		return nil
	}
	s.From = *res.Source
	s.Opts.From = res.Source.Name
	if s.fromClient, err = cluster.FromControlPlane(ctx, s.SSH, s.From.Name, s.From.APIServer, s.Cfg.SSH.CommandTimeout.Std()); err != nil {
		return err
	}
	s.Log.Info("已判定节点当前所属集群（源集群）", "from", s.From.Name, "ca", short(f.CAFingerprint))
	// 判定结果写回台账：作业 ID 是在判定之前生成的（那时还不知道源集群），
	// 台账的 from 字段才是权威记录。
	if s.Job != nil && s.Job.From == "" {
		s.Job.From = s.From.Name
		if err := s.Job.Save(); err != nil {
			return err
		}
	}
	return nil
}
