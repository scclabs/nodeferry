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

// status 是工具唯一保留的观察入口，也是"没有台账"之后唯一需要的那个：
//
//   - **它不读任何台账**：现算现报，答案永远和现实一致；
//   - **它读完就能回答三个问题**：这台机器现在属于谁、落地是否完好、它从哪来（上一次
//     身份归档在节点上，是脚本 detach 自己留下的，不是工具的状态）。
//
// 与 audit 的分工：audit 是"整个注册表 + 所有节点的规则化巡检"（能当定时任务跑），
// status 是"一台节点的现状剖面"（人在现场问它）。两者判据共用同一份实现。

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

	// Archive 是节点 backup 目录里最近的一次身份归档（它从哪来）。
	Archive *ArchiveInfo

	// Health 是"若它属于某集群"的落地健康问题；空表示healthy。
	Health []string
	// Notes 是供人阅读的事实（每条一行）。
	Notes []string
}

// ArchiveInfo 描述节点上最近一次身份归档。
type ArchiveInfo struct {
	Dir      string // 归档目录
	Tag      string // CLUSTER_TAG：归档时它属于哪个集群
	Master   string // MASTER_AT_SNAPSHOT
	Time     string // SNAPSHOT_TIME
	CAFP     string // CA_FP
	Restore  string // restore.sh 路径（人工恢复入口）
	HasMeta  bool
	MetaNote string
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

	// 来处：节点自己的归档目录（脚本 detach 写的），不是工具的台账。
	if a, err := s.readArchive(ctx); err != nil {
		st.Health = append(st.Health, fmt.Sprintf("读取节点归档目录失败: %v", err))
	} else if a != nil {
		st.Archive = a
		from := dashIfEmpty(a.Tag)
		st.Notes = append(st.Notes, fmt.Sprintf("最近归档：%s（集群=%s master=%s time=%s）", a.Dir, from, dashIfEmpty(a.Master), dashIfEmpty(a.Time)))
		if a.Restore != "" {
			st.Notes = append(st.Notes, fmt.Sprintf("人工恢复入口：%s", a.Restore))
		}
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
		} else {
			st.Notes = append(st.Notes, fmt.Sprintf("落地验收：%s 里 Ready、地址块在 IPAM 池内、代理指向该集群、cilium-agent 就绪", c.Name))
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

// readArchive 读节点上最近一次身份归档（只读命令，不经脚本）。
//
// 归档是脚本 detach 自己写的、留在节点上的东西：工具不落状态，但"它从哪来"这个问题的
// 答案本来就该由节点自己保管——换一台执行机、换一个操作者，答案都不会丢。
func (s *Session) readArchive(ctx context.Context) (*ArchiveInfo, error) {
	root := strings.TrimSpace(s.Cfg.Move.SnapshotDir)
	if root == "" {
		root = strings.TrimRight(s.Cfg.ToolsDir, "/") + "/backup"
	}
	probe := fmt.Sprintf(`set -u
b=%s
[ -d "$b" ] || exit 0
d="$(ls -1dt "$b"/detach-* "$b"/rollback-* 2>/dev/null | head -1)"
[ -n "$d" ] || exit 0
printf 'dir\t%%s\n' "$d"
m="$(ls -1dt "$b"/rollback-*/meta.env 2>/dev/null | head -1)"
if [ -n "$m" ]; then
  printf 'meta\t%%s\n' "$m"
  sed -n 's/^\([A-Z_]*\)=\(.*\)$/kv\t\1\t\2/p' "$m"
fi
[ -r "$d/restore.sh" ] && printf 'restore\t%%s\n' "$d/restore.sh"
exit 0`, sshx.ShellQuote(root))
	res, err := s.SSH.RunScript(ctx, s.NodeIP, probe)
	if err != nil {
		return nil, err
	}
	a := &ArchiveInfo{}
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		parts := strings.Split(strings.TrimSpace(line), "\t")
		if len(parts) < 2 {
			continue
		}
		switch parts[0] {
		case "dir":
			a.Dir = parts[1]
		case "restore":
			a.Restore = parts[1]
		case "meta":
			a.HasMeta = true
		case "kv":
			if len(parts) < 3 {
				continue
			}
			switch parts[1] {
			case "CLUSTER_TAG":
				a.Tag = parts[2]
			case "MASTER_AT_SNAPSHOT":
				a.Master = parts[2]
			case "SNAPSHOT_TIME":
				a.Time = parts[2]
			case "CA_FP":
				a.CAFP = parts[2]
			}
		}
	}
	if a.Dir == "" {
		return nil, nil
	}
	if !a.HasMeta {
		a.MetaNote = "该归档目录没有 meta.env（是身份文件归档而非快照）：文件仍可用于人工恢复"
	}
	return a, nil
}

func yesNo(b bool) string {
	if b {
		return "有"
	}
	return "无"
}
