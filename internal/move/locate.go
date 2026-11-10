package move

import (
	"context"
	"fmt"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// 节点"现在在哪儿、算不算搬完了"由工具自己判定，而不是让操作者先选命令、先报源集群。
//
// 依据是节点上的一组事实（见 nodefacts）：CA 指纹 + 是否还有 kubelet.conf。身份是唯一
// 可信事实，与集群注册表比对后只有三种结果，对应三条路径：
//
//	身份 == 目标集群，且身份文件完整 → 只做验收（1 步：重跑即体检）
//	身份 == 某个注册集群 S        → 有源路径（含源集群摘除与旧身份销毁：见 DefaultSteps）
//	无身份 / 未注册 / 只有半成品   → 无源路径（没有源集群摘除：见 NoSourceSteps）
//
// 其中"半成品"（有目标集群的 CA 但没有 kubelet.conf，即 join 只做了一半）必须走无源
// 路径去清理重做，而不是"只做验收"——这条判断只依赖节点上的文件，
// 因此中断多少次都能自愈。
//
// 于是 `--from` 从"必填"降级为"断言"：写了就要求与节点实际身份一致，不一致直接拒绝——
// 这恰好防住"复制粘贴时敲错源集群"这类真实故障，而不再是用户的负担。

// locateResult 是归属判定的结果。
type locateResult struct {
	Source   *registry.Cluster // 非 nil：走有源路径，源集群为它
	NoSource bool              // true：节点当前不属于任何注册集群（或无身份/半成品）
	InTarget bool              // true：节点已是目标集群的完整成员（只做验收）
}

// nodeIdentity 是判定所需的节点侧事实（从 nodefacts 抽出，便于穷举单测）。
type nodeIdentity struct {
	// CAFingerprint 为空表示节点上没有集群 CA（干净，或已被摘除）。
	CAFingerprint string
	// KubeletConf 表示 /etc/kubernetes/kubelet.conf 存在：kubeadm join 真正写完身份的标志。
	KubeletConf bool
}

// completeMember 表示节点是某集群的**完整**成员：既有该集群的 CA，也有加载它的 kubelet.conf。
//
// 两个条件缺一不可：只有 CA 而没有 kubelet.conf 是 join 半途而废（kubeadm 先落 PKI 后写
// kubelet.conf），此时把它当"已经搬完"会卡在验收上；把它当"没搬"才能清理重做。
func (n nodeIdentity) completeMember(ca string) bool {
	return ca != "" && n.CAFingerprint == ca && n.KubeletConf
}

// detectSource 是归属判定的全部逻辑（无 IO，便于穷举单测）。
//
// reset 表示操作者显式要求"不管现在是什么身份都清掉重做"。它只影响一种情况：
// 节点已是目标集群的完整成员时说"去重置"——那是"接错了想重来"，走无源路径。
func detectSource(id nodeIdentity, declared *registry.Cluster, to registry.Cluster, all []registry.Cluster, reset bool) (locateResult, error) {
	nodeCA := id.CAFingerprint
	inTarget := id.completeMember(to.CAFingerprint)
	// 声明了 --from 时的三种一致/不一致情况。
	if declared != nil {
		switch {
		case nodeCA == "" && !id.KubeletConf:
			return locateResult{}, fmt.Errorf("节点上没有 /etc/kubernetes/ssl/ca.crt（没有集群身份），不属于 --from %s；"+
				"如果这是一台待接入的节点，去掉 --from 即可（工具会按无源接入处理）", declared.Name)
		case inTarget:
			if reset {
				return locateResult{NoSource: true}, nil
			}
			// 已经是目标成员：这里**不能**让 --from 断言拦人。中断后重跑、批量重跑时，
			// 最前面几台往往已经搬完，"重跑同一条命令就是续跑"这句话必须对它们也成立。
			// 放行的风险为零——只做验收是纯只读的；不确定性用一条 WARN 讲清楚。
			return locateResult{InTarget: true}, nil
		case nodeCA == declared.CAFingerprint:
			return locateResult{Source: declared}, nil
		case nodeCA == to.CAFingerprint:
			// 上一次接入目标集群只做了一半（kubeadm 先落 PKI 后写 kubelet.conf），
			// 而操作者又照抄了带 --from 的旧命令。给出唯一的正确动作，而不是"位置不明"。
			return locateResult{}, fmt.Errorf("节点上已经有目标集群 %s 的 CA，但没有 kubelet.conf（上一次 join 半途而废）："+
				"去掉 --from 重跑同一条命令即可，工具会清理残留后重做", to.Name)
		}
		// 身份与声明的源集群不符：这是"敲错源集群"，必须拒绝而不是猜。
		switch others := clustersByCA(all, nodeCA, to.Name); len(others) {
		case 1:
			return locateResult{}, fmt.Errorf("节点实际属于集群 %s，而不是 --from 指定的 %s：请改用 --from %s，或去掉 --from 由工具判定",
				others[0].Name, declared.Name, others[0].Name)
		case 0:
			return locateResult{}, fmt.Errorf("节点的 CA 指纹（%s）不在集群注册表里：位置不明。"+
				"去掉 --from 按无源接入处理（节点上有完整旧身份时还需 --reset 清理）", short(nodeCA))
		default:
			return locateResult{}, fmt.Errorf("注册表里有 %d 个集群的 CA 与节点一致（%s）：无法判定，请显式指定 --from",
				len(others), short(nodeCA))
		}
	}

	switch {
	case nodeCA == "" && !id.KubeletConf:
		// 干净节点：没有身份，也没有半成品引导残留。
		return locateResult{NoSource: true}, nil
	case inTarget:
		// 已经是目标集群的完整成员：只做验收（重跑即体检）。
		if reset {
			return locateResult{NoSource: true}, nil
		}
		return locateResult{InTarget: true}, nil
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
	toolsDir, err := s.nodeToolsDir(ctx)
	if err != nil {
		return nodefacts.Facts{}, err
	}
	f, err := nodefacts.Collect(ctx, s.SSH, s.NodeIP, toolsDir)
	if err != nil {
		return nodefacts.Facts{}, fmt.Errorf("无法采集节点 %s 的事实: %w", s.NodeIP, err)
	}
	s.facts = &f
	return f, nil
}

// detectLocation 判定节点当前归属，并把结果（路径）落到 Session 上。
//
// 三种路径都在这里定型，后续所有步骤只看 s.path：步骤表、门禁松紧、日志用词全部由它派生。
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
	id := nodeIdentity{CAFingerprint: f.CAFingerprint, KubeletConf: f.KubeletConf}
	res, err := detectSource(id, declared, s.To, s.Reg.All(), s.Opts.Reset)
	if err != nil {
		return err
	}
	if res.InTarget {
		s.path = PathVerifyOnly
		if s.Opts.From != "" {
			s.Log.Warn("节点已经是目标集群的成员：忽略 --from 断言，本次只做验收（纯只读、无改动）",
				"node", s.label(), "from", s.Opts.From, "to", s.To.Name)
		}
		s.Opts.From = ""
		s.Log.Info("节点已经是目标集群的成员：本次只做验收（纯只读）",
			"to", s.To.Name, "ca", short(f.CAFingerprint))
		return nil
	}
	if res.NoSource {
		s.path = PathNoSource
		s.Opts.From = ""
		s.Log.Warn("节点当前没有完整集群身份：按“无源接入”执行（没有源集群摘除，也不留存旧身份）",
			"node", s.label(), "ca", dashIfEmpty(short(f.CAFingerprint)))
		return nil
	}
	s.path = PathSource
	s.From = *res.Source
	s.Opts.From = res.Source.Name
	if s.fromClient, err = cluster.FromControlPlane(ctx, s.SSH, s.From.Name, s.From.APIServer, s.Cfg.SSH.CommandTimeout.Std()); err != nil {
		return err
	}
	s.Log.Info("已判定节点当前所属集群（源集群）", "from", s.From.Name, "ca", short(f.CAFingerprint))
	return nil
}
