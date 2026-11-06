package move

import (
	"context"
	"fmt"
	"strings"
	"time"

	"log/slog"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// status 是只读的节点现状入口，回答两个问题：这台机器现在属于谁、落脚是否完好。
//
// 现算现报（读节点事实 + 集群注册表），答案永远和现实一致；历史只在日志里。
//
// 它是只读的：不写文件、不动集群。

// StatusOptions 是 status 的输入。
type StatusOptions struct {
	Node string // IP 或 node 名
	From string // 用名字定位时去哪个集群查；缺省遍历注册表
}

// NodeStatus 是一台节点的只读剖面。全部字段都是"此刻的事实"，没有历史。
type NodeStatus struct {
	NodeName    string
	NodeIP      string
	CollectedAt time.Time
	Facts       nodefacts.Facts

	// Cluster 是节点当前身份所属的注册集群名；空表示没有可判定的归属。
	Cluster string
	// ClusterKind 说明这个身份完不完整：
	//   member        完整成员（CA + kubelet.conf）
	//   half-join     只有 CA 没有 kubelet.conf（kubeadm join 半途而废）
	//   bootstrap     只有引导残留（bootstrap-kubelet.conf）
	//   detached      没有任何身份/残留（干净或已被摘除）
	//   unregistered  CA 不在注册表里
	ClusterKind string

	// Health 是"若它属于某集群"的落地健康问题；空表示healthy。
	Health []string
	// Notes 是供人阅读的事实（每条一行）。
	Notes []string
}

// OK 表示这台节点现在没有发现任何问题（供 CLI 决定退出码）。
func (st *NodeStatus) OK() bool { return len(st.Health) == 0 }

// RunStatus 采集一台节点的现状。纯只读：不写文件、不动集群、不落台账。
func RunStatus(ctx context.Context, opts StatusOptions, cfg config.Config, reg *registry.Registry, ssh *sshx.Client, log *slog.Logger) (*NodeStatus, error) {
	if strings.TrimSpace(opts.Node) == "" {
		return nil, fmt.Errorf("必须指定 --node <ip|name>")
	}
	s := &Session{Cfg: cfg, Reg: reg, SSH: ssh, Log: log, Opts: Options{Node: opts.Node, From: opts.From}}
	if err := s.resolveNodeOnly(ctx); err != nil {
		return nil, err
	}
	facts, err := s.nodeFacts(ctx)
	if err != nil {
		return nil, err
	}
	st := &NodeStatus{
		NodeName: s.NodeName, NodeIP: s.NodeIP, CollectedAt: facts.CollectedAt, Facts: facts,
	}
	st.Notes = append(st.Notes,
		fmt.Sprintf("节点 %s(%s) hostname=%s", s.NodeName, s.NodeIP, dashIfEmpty(facts.Hostname)),
		fmt.Sprintf("kubelet=%s containerd=%s kubelet.conf=%s bootstrap-kubelet.conf=%s",
			facts.KubeletState, dashIfEmpty(facts.ContainerdVersion), yesNo(facts.KubeletConf), yesNo(facts.BootstrapKubeletConf)),
		fmt.Sprintf("客户端证书 CN=%s 剩余 %d 天", dashIfEmpty(facts.ClientCertCN), facts.CertDaysLeft),
		fmt.Sprintf("代理 upstream=%s", dashIfEmpty(strings.Join(facts.ProxyUpstreams, ","))),
	)

	// 归属：CA 指纹与注册表比对（与搬运时的判定同一份逻辑）。
	st.Cluster, st.ClusterKind = classifyIdentity(facts, reg.All())
	switch st.ClusterKind {
	case "member":
		st.Notes = append(st.Notes, fmt.Sprintf("身份：%s 的完整成员", st.Cluster))
	case "half-join":
		st.Notes = append(st.Notes, fmt.Sprintf("身份：%s 的 CA 已在节点上，但没有 kubelet.conf —— 上一次 join 半途而废（重跑 move 会自动清理后重做）", st.Cluster))
	case "bootstrap":
		st.Notes = append(st.Notes, "身份：只剩引导残留（bootstrap-kubelet.conf），没有集群身份")
	case "detached":
		st.Notes = append(st.Notes, "身份：无（干净节点，或已被摘除）")
	default:
		st.Notes = append(st.Notes, fmt.Sprintf("身份：CA %s 不属于注册表里任何集群（可能是已下线/未登记的集群）", short(facts.CAFingerprint)))
	}

	// 落地健康：若它自称是某个注册集群的成员，就用搬运的验收判据核对一遍。
	if st.ClusterKind == "member" {
		c, err := reg.Get(st.Cluster)
		if err != nil {
			return nil, err
		}
		client, err := cluster.FromControlPlane(ctx, ssh, c.Name, c.APIServer, cfg.SSH.CommandTimeout.Std())
		if err != nil {
			st.Health = append(st.Health, fmt.Sprintf("连接 %s 控制面失败: %v", c.Name, err))
			return st, nil
		}
		vs := &Session{
			Cfg: cfg, Reg: reg, SSH: ssh, Log: log, Opts: Options{ReadyTimeout: cfg.Move.ReadyTimeout.Std()},
			To: c, toClient: client, NodeName: s.NodeName, NodeIP: s.NodeIP, facts: &facts, path: PathVerifyOnly,
		}
		if err := verifyFinal(ctx, vs); err != nil {
			st.Health = append(st.Health, fmt.Sprintf("%s 里落地未通过验收: %v", c.Name, err))
		} else if usesLocalProxy(facts) {
			st.Notes = append(st.Notes, fmt.Sprintf("落地验收：%s 里 Ready、地址块在 IPAM 池内、代理指向该集群、cilium-agent 就绪", c.Name))
		} else {
			// 说明"少核对了一项以及为什么"：不写出来，读的人会以为漏了检查。
			st.Notes = append(st.Notes, fmt.Sprintf("落地验收：%s 里 Ready、地址块在 IPAM 池内、cilium-agent 就绪；本机是控制面（自带 apiserver、无 nginx-proxy），代理 upstream 无需核对", c.Name))
		}
	}
	return st, nil
}

// classifyIdentity 把"节点上的身份事实"翻译成人能读的归属结论。
//
// 与 detectSource 的区别只有立场：那边问"该怎么走"，这边问"现在是什么"。
func classifyIdentity(f nodefacts.Facts, all []registry.Cluster) (name, kind string) {
	if f.CAFingerprint == "" {
		if f.BootstrapKubeletConf {
			return "", "bootstrap"
		}
		return "", "detached"
	}
	var matched []string
	for _, c := range all {
		if c.CAFingerprint == f.CAFingerprint {
			matched = append(matched, c.Name)
		}
	}
	if len(matched) == 0 {
		return "", "unregistered"
	}
	// 注册表里同一套集群注册两遍时取第一个，但把重复说出来（与搬运判定一致：那边直接拒绝）。
	if len(matched) > 1 {
		name = strings.Join(matched, "/")
	} else {
		name = matched[0]
	}
	if !f.KubeletConf {
		return name, "half-join"
	}
	return name, "member"
}

// nodeFacts 的采集需要一个 NodeIP；status 允许只给名字（遍历注册表找 IP）。
func (s *Session) resolveNodeOnly(ctx context.Context) error {
	arg := strings.TrimSpace(s.Opts.Node)
	// 用名字定位：注册表里所有集群都查一遍（集群通常只有两三套），找到内网 IP。
	if !isIP(arg) {
		var clusters []registry.Cluster
		if s.Opts.From != "" {
			c, err := s.Reg.Get(s.Opts.From)
			if err != nil {
				return err
			}
			clusters = []registry.Cluster{c}
		} else {
			clusters = s.Reg.All()
		}
		for _, c := range clusters {
			client, err := cluster.FromControlPlane(ctx, s.SSH, c.Name, c.APIServer, s.Cfg.SSH.CommandTimeout.Std())
			if err != nil {
				continue
			}
			n, err := client.Node(ctx, arg)
			if err != nil || n == nil {
				continue
			}
			s.NodeName = n.Name
			s.NodeIP = cluster.NodeInternalIP(*n)
			break
		}
		if s.NodeIP == "" {
			return fmt.Errorf("按名字 %q 找不到节点（可用 IP 直接查，或加 --from <集群> 限定在哪个集群里找）", arg)
		}
		return nil
	}
	s.NodeIP = arg
	// IP 反查名字：能查到就用集群里的名字，查不到就用机器自己的 hostname。
	for _, c := range s.Reg.All() {
		client, err := cluster.FromControlPlane(ctx, s.SSH, c.Name, c.APIServer, s.Cfg.SSH.CommandTimeout.Std())
		if err != nil {
			continue
		}
		if n, err := client.NodeByIP(ctx, arg); err == nil && n != nil {
			s.NodeName = n.Name
			return nil
		}
	}
	host, err := s.SSH.Run(ctx, arg, "hostname")
	if err != nil {
		return fmt.Errorf("已给出 IP %s，但注册表里没有该节点且无法通过 SSH 取到主机名: %w", arg, err)
	}
	s.NodeName = strings.TrimSpace(host.Stdout)
	if s.NodeName == "" {
		return fmt.Errorf("无法确定 %s 的节点名", arg)
	}
	return nil
}

func yesNo(b bool) string {
	if b {
		return "有"
	}
	return "无"
}
