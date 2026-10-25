package audit

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// RegistryCheck 校验注册表自身的可用性与独立性。
type RegistryCheck struct{}

// ID 实现 Check。
func (RegistryCheck) ID() string { return "registry" }

// Title 实现 Check。
func (RegistryCheck) Title() string { return "集群注册表" }

// Run 实现 Check。
func (RegistryCheck) Run(st *State) []Finding {
	const id = "registry"
	var out []Finding
	if len(st.Clusters) == 0 {
		return []Finding{finding(id, LevelFail, "registry", "没有任何集群被采集到（检查 clusters 配置）")}
	}
	names := make([]string, 0, len(st.Clusters))
	for _, c := range st.Clusters {
		names = append(names, fmt.Sprintf("%s(%s)", c.Name, short(c.Spec.CAFingerprint)))
	}
	out = append(out, finding(id, LevelOK, "registry", "已配置 %d 个集群: %s", len(st.Clusters), strings.Join(names, ", ")))

	// 同一 CA 指纹出现在两个集群 → 说明它们其实不是独立集群，跨集群校验会全部失效。
	seen := map[string][]string{}
	for _, c := range st.Clusters {
		seen[c.Spec.CAFingerprint] = append(seen[c.Spec.CAFingerprint], c.Name)
	}
	for fp, cs := range seen {
		if len(cs) > 1 {
			out = append(out, finding(id, LevelFail, "registry",
				"集群 %s 的 CA 指纹相同（%s）：它们不是独立集群，跨集群身份校验会失效",
				strings.Join(cs, "/"), short(fp)))
		}
	}
	if len(st.Clusters) < 2 {
		out = append(out, finding(id, LevelWarn, "registry", "只配置了 1 个集群：跨集群平移（move）不可用"))
	}
	return out
}

// ClusterCACheck 校验"注册表声明的 CA"与"控制面实际 CA"一致。
type ClusterCACheck struct{}

// ID 实现 Check。
func (ClusterCACheck) ID() string { return "cluster-ca" }

// Title 实现 Check。
func (ClusterCACheck) Title() string { return "集群 CA 身份" }

// Run 实现 Check。
func (ClusterCACheck) Run(st *State) []Finding {
	const id = "cluster-ca"
	var out []Finding
	for _, c := range st.Clusters {
		target := c.Name
		switch {
		case c.SSHErr != nil:
			out = append(out, finding(id, LevelFail, target, "控制面 %s 不可达: %v", c.Spec.APIServer, c.SSHErr))
			continue
		case c.CAErr != nil:
			out = append(out, finding(id, LevelFail, target, "读取控制面 CA 失败: %v", c.CAErr))
			continue
		}
		if c.CAActual != c.Spec.CAFingerprint {
			out = append(out, Finding{
				Check: id, Level: LevelFail, Target: target,
				Message: fmt.Sprintf("CA 指纹与注册表不一致：实际 %s ≠ 注册表 %s（CA 轮换或注册表过期，迁移必失败）",
					short(c.CAActual), short(c.Spec.CAFingerprint)),
				Detail: map[string]any{"actual": c.CAActual, "registry": c.Spec.CAFingerprint},
			})
			continue
		}
		if c.CAFromKubeconfig != "" && c.CAFromKubeconfig != c.CAActual {
			out = append(out, finding(id, LevelFail, target,
				"控制面 admin.conf 信任的 CA（%s）与其 /etc/kubernetes/ssl/ca.crt（%s）不一致：kubeconfig 可能属于别的集群",
				short(c.CAFromKubeconfig), short(c.CAActual)))
			continue
		}
		out = append(out, finding(id, LevelOK, target, "CA 指纹与注册表一致（%s，控制面 %s）", short(c.CAActual), c.Spec.APIServer))
	}
	return out
}

// ClusterHealthCheck 校验集群自身的健康与版本一致性。
type ClusterHealthCheck struct{}

// ID 实现 Check。
func (ClusterHealthCheck) ID() string { return "cluster-health" }

// Title 实现 Check。
func (ClusterHealthCheck) Title() string { return "集群健康与版本" }

// Run 实现 Check。
func (ClusterHealthCheck) Run(st *State) []Finding {
	const id = "cluster-health"
	var out []Finding
	for _, c := range st.Clusters {
		target := c.Name
		if c.ClientErr != nil {
			out = append(out, finding(id, LevelFail, target, "构造 API 客户端失败: %v", c.ClientErr))
			continue
		}
		if c.ReadyZErr != nil {
			out = append(out, finding(id, LevelFail, target, "apiserver /readyz 失败: %v", c.ReadyZErr))
		} else if c.ReadyZ != "ok" {
			out = append(out, finding(id, LevelFail, target, "apiserver /readyz 返回 %q（期望 ok）", c.ReadyZ))
		} else {
			out = append(out, finding(id, LevelOK, target, "apiserver /readyz=ok，%d 个节点", len(c.Nodes)))
		}
		if c.NodesErr != nil {
			out = append(out, finding(id, LevelFail, target, "列取节点失败: %v", c.NodesErr))
			continue
		}
		var notReady []string
		workers := 0
		for _, n := range c.Nodes {
			if !isNodeReady(n) {
				notReady = append(notReady, n.Name)
			}
			if _, isCP := n.Labels[ControlPlaneRoleLabel]; !isCP {
				workers++
			}
		}
		if len(notReady) > 0 {
			sort.Strings(notReady)
			out = append(out, finding(id, LevelFail, target, "非 Ready 节点: %s", strings.Join(notReady, ", ")))
		} else {
			out = append(out, finding(id, LevelOK, target, "全部 %d 个节点 Ready（worker %d 台）", len(c.Nodes), workers))
		}
		kubeVers := uniqueVersions(c.Nodes, func(n corev1.Node) string { return n.Status.NodeInfo.KubeletVersion })
		switch len(kubeVers) {
		case 0:
			// 所有节点都读不到版本：既不能报"分叉"（会给出空列表），也不能当通过。
			out = append(out, finding(id, LevelWarn, target, "读不到任何节点的 kubelet 版本（NodeInfo 为空？）"))
		case 1:
			out = append(out, finding(id, LevelOK, target, "kubelet 版本一致: %s", kubeVers[0]))
		default:
			out = append(out, finding(id, LevelWarn, target, "kubelet 版本分叉: %s（迁移需 --allow-skew 或先对齐）", strings.Join(kubeVers, ", ")))
		}
		rtVers := uniqueVersions(c.Nodes, func(n corev1.Node) string { return n.Status.NodeInfo.ContainerRuntimeVersion })
		switch len(rtVers) {
		case 0:
			out = append(out, finding(id, LevelWarn, target, "读不到任何节点的容器运行时版本（NodeInfo 为空？）"))
		case 1:
			out = append(out, finding(id, LevelOK, target, "容器运行时一致: %s", rtVers[0]))
		default:
			out = append(out, finding(id, LevelWarn, target, "容器运行时版本分叉: %s", strings.Join(rtVers, ", ")))
		}
	}
	return out
}

// NodeCheck 校验每台计算节点的本地状态与身份归属。
type NodeCheck struct{}

// ID 实现 Check。
func (NodeCheck) ID() string { return "node" }

// Title 实现 Check。
func (NodeCheck) Title() string { return "计算节点本地状态" }

// Run 实现 Check。
func (NodeCheck) Run(st *State) []Finding {
	const id = "node"
	var out []Finding
	specs := map[string]clusterSpec{}
	for _, c := range st.Clusters {
		specs[c.Name] = clusterSpec{ca: c.Spec.CAFingerprint, cps: c.Spec.ControlPlanes}
	}
	for _, n := range st.Nodes {
		target := fmt.Sprintf("%s/%s", n.Cluster, n.IP)
		if n.Err != nil {
			out = append(out, finding(id, LevelFail, target, "采集失败: %v", n.Err))
			continue
		}
		spec := specs[n.Cluster]
		f := n.Facts

		if f.KubeletState != "active" {
			out = append(out, finding(id, LevelFail, target, "kubelet 状态为 %s（应为 active）", f.KubeletState))
		} else {
			out = append(out, finding(id, LevelOK, target, "kubelet active（%s）", dash(f.KubeletVersion)))
		}

		switch {
		case f.CAFingerprint == "":
			out = append(out, finding(id, LevelFail, target, "读不到 /etc/kubernetes/ssl/ca.crt，无法确认节点归属"))
		case spec.ca != "" && f.CAFingerprint != spec.ca:
			out = append(out, finding(id, LevelFail, target,
				"节点 CA 指纹（%s）不属于集群 %s（应为 %s）：疑似半切换或串集群",
				short(f.CAFingerprint), n.Cluster, short(spec.ca)))
		default:
			out = append(out, finding(id, LevelOK, target, "CA 指纹属于集群 %s", n.Cluster))
		}

		switch {
		case f.ClientCertNotAfter.IsZero():
			out = append(out, finding(id, LevelWarn, target, "读不到 kubelet 客户端证书（kubelet-client-current.pem）"))
		case f.CertDaysLeft < st.Thresholds.CertFailDays:
			out = append(out, finding(id, LevelFail, target,
				"客户端证书仅剩 %d 天（%s，CN=%s），低于 %d 天阈值：需重新签发",
				f.CertDaysLeft, f.ClientCertNotAfter.Format("2006-01-02"), f.ClientCertCN, st.Thresholds.CertFailDays))
		case f.CertDaysLeft < st.Thresholds.CertWarnDays:
			out = append(out, finding(id, LevelWarn, target,
				"客户端证书剩余 %d 天（%s），低于 %d 天预警线", f.CertDaysLeft,
				f.ClientCertNotAfter.Format("2006-01-02"), st.Thresholds.CertWarnDays))
		default:
			out = append(out, finding(id, LevelOK, target, "客户端证书剩余 %d 天（CN=%s）", f.CertDaysLeft, f.ClientCertCN))
		}

		if len(f.ProxyUpstreams) == 0 {
			out = append(out, finding(id, LevelWarn, target, "读不到 nginx-proxy upstream（%s）", dash(f.KubeletServer)))
		} else if len(spec.cps) > 0 && !sameSet(f.ProxyUpstreams, spec.cps) {
			out = append(out, finding(id, LevelFail, target,
				"nginx-proxy upstream=%s 与集群 %s 的控制面 %s 不一致：kubelet 会连错集群",
				strings.Join(f.ProxyUpstreams, ","), n.Cluster, strings.Join(spec.cps, ",")))
		} else {
			out = append(out, finding(id, LevelOK, target, "nginx-proxy upstream 指向集群 %s 控制面", n.Cluster))
		}

		if st.Thresholds.StagingWarnMB > 0 && f.StagingMB > st.Thresholds.StagingWarnMB {
			out = append(out, finding(id, LevelWarn, target, "staging 目录占用 %dMB（>%dMB），可清理旧副本", f.StagingMB, st.Thresholds.StagingWarnMB))
		}
		if len(f.IdentityStores) > 0 {
			out = append(out, finding(id, LevelWarn, target,
				"存在双身份库 %s：两套集群凭据常驻同一节点，确认是否仍需要（A″ 备选方案）", strings.Join(f.IdentityStores, ",")))
		}
	}
	if len(out) == 0 {
		out = append(out, finding(id, LevelOK, "nodes", "没有需要巡检的计算节点"))
	}
	return out
}

// ControlPlaneHygieneCheck 检查控制面上的凭据残留。
//
// join 流程需要在控制面短暂写入含明文 bootstrap token 的 env 文件；正常路径会立即删除，
// 但人工操作（或历史 bash 流程）很容易留下它们。这里把它变成显式结论而不是"看运气"。
type ControlPlaneHygieneCheck struct{}

// ID 实现 Check。
func (ControlPlaneHygieneCheck) ID() string { return "cp-hygiene" }

// Title 实现 Check。
func (ControlPlaneHygieneCheck) Title() string { return "控制面凭据残留" }

// Run 实现 Check。
func (ControlPlaneHygieneCheck) Run(st *State) []Finding {
	const id = "cp-hygiene"
	var out []Finding
	for _, c := range st.Clusters {
		target := c.Name
		switch {
		case c.SSHErr != nil:
			out = append(out, finding(id, LevelWarn, target, "控制面不可达，跳过凭据残留检查"))
		case c.TokenResidueErr != nil:
			out = append(out, finding(id, LevelWarn, target, "读取控制面 join-env 残留失败: %v", c.TokenResidueErr))
		case len(c.TokenResidue) > 0:
			out = append(out, Finding{
				Check: id, Level: LevelWarn, Target: target,
				Message: fmt.Sprintf("控制面遗留 %d 个 join-env 文件（含明文 bootstrap token，应立即删除）: %s",
					len(c.TokenResidue), strings.Join(c.TokenResidue, ", ")),
				Detail: map[string]any{"files": c.TokenResidue},
			})
		default:
			out = append(out, finding(id, LevelOK, target, "控制面无 join-env 凭据残留"))
		}
	}
	return out
}

// DualMembershipCheck 检查同一节点是否被两套集群同时认为是成员。
type DualMembershipCheck struct{}

// ID 实现 Check。
func (DualMembershipCheck) ID() string { return "dual-membership" }

// Title 实现 Check。
func (DualMembershipCheck) Title() string { return "节点双归属" }

// Run 实现 Check。
func (DualMembershipCheck) Run(st *State) []Finding {
	const id = "dual-membership"
	ownership := map[string][]string{}
	total := 0
	for _, c := range st.Clusters {
		for _, n := range c.Nodes {
			ownership[n.Name] = append(ownership[n.Name], c.Name)
			total++
		}
	}
	var out []Finding
	for name, owners := range ownership {
		if len(owners) > 1 {
			sort.Strings(owners)
			out = append(out, finding(id, LevelFail, name,
				"同名节点同时存在于集群 %s：节点双归属，迁移前必须先弄清它到底属于哪个集群（工具只会自动清理“已死且确属本机”的旧记录，活的成员一律拒绝执行）", strings.Join(owners, "/")))
		}
	}
	if len(out) == 0 {
		out = append(out, finding(id, LevelOK, "clusters", "无双重归属（共扫描 %d 个节点对象）", total))
	}
	return out
}

// LocalHygieneCheck 检查执行机上的磁盘与目录堆积。
type LocalHygieneCheck struct{}

// ID 实现 Check。
func (LocalHygieneCheck) ID() string { return "local-hygiene" }

// Title 实现 Check。
func (LocalHygieneCheck) Title() string { return "执行机卫生" }

// Run 实现 Check。
func (LocalHygieneCheck) Run(st *State) []Finding {
	const id = "local-hygiene"
	var out []Finding
	l := st.Local
	if st.Thresholds.MinDiskMB > 0 && l.DiskFreeMB > 0 && l.DiskFreeMB < st.Thresholds.MinDiskMB {
		out = append(out, finding(id, LevelFail, l.Hostname,
			"磁盘可用 %dMB 低于 %dMB：平移会在中途失败", l.DiskFreeMB, st.Thresholds.MinDiskMB))
	} else {
		out = append(out, finding(id, LevelOK, l.Hostname, "磁盘可用 %dMB", l.DiskFreeMB))
	}
	if st.Thresholds.BackupWarnMB > 0 && l.BackupMB > st.Thresholds.BackupWarnMB {
		out = append(out, finding(id, LevelWarn, l.Hostname, "旧备份目录 %dMB 超过 %dMB（≤0.2 的归档残留，当前版本不再写入），建议清理", l.BackupMB, st.Thresholds.BackupWarnMB))
	}
	out = append(out, finding(id, LevelOK, l.Hostname,
		"备份 %dMB / 日志 %dMB / staging %dMB / 旧作业目录 %d 个（≤0.2 的台账残留，可删）", l.BackupMB, l.LogsMB, l.StagingMB, l.JobsCount))
	return out
}

// ---- 小工具 ----

type clusterSpec struct {
	ca  string
	cps []string
}

// uniqueVersions 收集节点上报的某个版本字段的去重集合（空值忽略）。
func uniqueVersions(nodes []corev1.Node, pick func(corev1.Node) string) []string {
	seen := map[string]struct{}{}
	for _, n := range nodes {
		v := strings.TrimSpace(pick(n))
		if v == "" {
			continue
		}
		seen[v] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func sameSet(a, b []string) bool {
	x := slices.Clone(a)
	y := slices.Clone(b)
	sort.Strings(x)
	sort.Strings(y)
	return slices.Equal(x, y)
}

// isNodeReady 判断 Node 的 Ready 条件。
func isNodeReady(n corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func short(fp string) string {
	if len(fp) <= 12 {
		return fp
	}
	return fp[:12] + "…"
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
