package audit

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

const fpMaas = "cfb35f3c9c19a5570cd0da1a0ee619ad2403ba47341621f92daa73257da36675"
const fpMlops = "9b36ca802de5ae95aa6d804c5403f2667ade2ab899b39266b76cb1ae62269eb9"

func readyNode(name, ip, podCIDR string) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{PodCIDR: podCIDR},
		Status: corev1.NodeStatus{
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: "v1.36.4", ContainerRuntimeVersion: "containerd://2.3.5"},
		},
	}
}

func baseState() *State {
	return &State{
		CollectedAt: time.Now(),
		Thresholds:  Thresholds{CertWarnDays: 30, CertFailDays: 7, MinDiskMB: 2048, BackupWarnMB: 5120, StagingWarnMB: 2048},
		Local:       LocalState{Hostname: "cp1", DiskFreeMB: 50000},
		Clusters: []ClusterState{
			{
				Name:     "maas",
				Spec:     registry.Cluster{Name: "maas", APIServer: "192.168.3.21", ControlPlanes: []string{"192.168.3.21"}, CAFingerprint: fpMaas},
				CAActual: fpMaas, CAFromKubeconfig: fpMaas, ReadyZ: "ok", SSHReachable: true,
				Nodes: []corev1.Node{readyNode("cn-50", "192.168.3.50", "172.24.8.0/24")},
			},
			{
				Name:     "mlops",
				Spec:     registry.Cluster{Name: "mlops", APIServer: "192.168.3.31", ControlPlanes: []string{"192.168.3.31"}, CAFingerprint: fpMlops},
				CAActual: fpMlops, CAFromKubeconfig: fpMlops, ReadyZ: "ok", SSHReachable: true,
			},
		},
	}
}

func healthyNode() NodeState {
	return NodeState{
		Cluster: "maas", Name: "cn-50", IP: "192.168.3.50",
		Facts: nodefacts.Facts{
			Host: "192.168.3.50", KubeletState: "active",
			CAFingerprint: fpMaas, CertDaysLeft: 353, ClientCertCN: "system:node:cn-50",
			ClientCertNotAfter: time.Now().Add(353 * 24 * time.Hour),
			ProxyUpstreams:     []string{"192.168.3.21"}, KubeletServer: "https://localhost:6443",
		},
	}
}

// findingsFor 跑单条规则，返回其结论。
func findingsFor(t *testing.T, c Check, st *State) []Finding {
	t.Helper()
	return c.Run(st)
}

func has(fs []Finding, level Level, substr string) bool {
	for _, f := range fs {
		if f.Level == level && strings.Contains(f.Message, substr) {
			return true
		}
	}
	return false
}

func TestRegistryCheckFlagsSharedCA(t *testing.T) {
	st := baseState()
	st.Clusters[1].Spec.CAFingerprint = fpMaas // 两套集群同一个 CA：跨集群校验失去意义
	if fs := findingsFor(t, RegistryCheck{}, st); !has(fs, LevelFail, "不是独立集群") {
		t.Fatalf("同 CA 必须判 FAIL，实际: %+v", fs)
	}
}

func TestClusterCACheckDetectsDrift(t *testing.T) {
	st := baseState()
	st.Clusters[0].CAActual = fpMlops // 控制面 CA 与注册表不一致（CA 轮换）
	if fs := findingsFor(t, ClusterCACheck{}, st); !has(fs, LevelFail, "CA 指纹与注册表不一致") {
		t.Fatalf("CA 漂移必须判 FAIL，实际: %+v", fs)
	}
	st = baseState()
	if fs := findingsFor(t, ClusterCACheck{}, st); has(fs, LevelFail, "") {
		t.Fatalf("健康集群不该有 FAIL: %+v", fs)
	}
}

func TestClusterCACheckFlagsKubeconfigFromOtherCluster(t *testing.T) {
	st := baseState()
	st.Clusters[0].CAFromKubeconfig = fpMlops // 读到的 admin.conf 属于别的集群
	if fs := findingsFor(t, ClusterCACheck{}, st); !has(fs, LevelFail, "可能属于别的集群") {
		t.Fatalf("kubeconfig 与 ca.crt 不一致必须判 FAIL，实际: %+v", fs)
	}
}

func TestClusterHealthCheckFlagsNotReady(t *testing.T) {
	st := baseState()
	n := readyNode("cn-50", "192.168.3.50", "172.24.8.0/24")
	n.Status.Conditions[0].Status = corev1.ConditionFalse
	st.Clusters[0].Nodes = []corev1.Node{n}
	if fs := findingsFor(t, ClusterHealthCheck{}, st); !has(fs, LevelFail, "非 Ready 节点") {
		t.Fatalf("非 Ready 节点必须判 FAIL，实际: %+v", fs)
	}
}

func TestNodeCheckDetectsHalfSwitch(t *testing.T) {
	st := baseState()
	n := healthyNode()
	n.Facts.CAFingerprint = fpMlops // 节点身份属于另一个集群
	st.Nodes = []NodeState{n}
	if fs := findingsFor(t, NodeCheck{}, st); !has(fs, LevelFail, "不属于集群") {
		t.Fatalf("串集群必须判 FAIL，实际: %+v", fs)
	}
}

func TestNodeCheckDetectsWrongProxyUpstream(t *testing.T) {
	st := baseState()
	n := healthyNode()
	n.Facts.ProxyUpstreams = []string{"192.168.3.31"} // 指向了另一个集群的控制面
	st.Nodes = []NodeState{n}
	if fs := findingsFor(t, NodeCheck{}, st); !has(fs, LevelFail, "upstream") {
		t.Fatalf("代理指错集群必须判 FAIL，实际: %+v", fs)
	}
}

func TestNodeCheckCertExpiry(t *testing.T) {
	st := baseState()
	n := healthyNode()
	n.Facts.CertDaysLeft = 3
	st.Nodes = []NodeState{n}
	if fs := findingsFor(t, NodeCheck{}, st); !has(fs, LevelFail, "低于 7 天阈值") {
		t.Fatalf("证书 3 天必须判 FAIL，实际: %+v", fs)
	}
	n.Facts.CertDaysLeft = 20
	st.Nodes = []NodeState{n}
	if fs := findingsFor(t, NodeCheck{}, st); !has(fs, LevelWarn, "预警线") {
		t.Fatalf("证书 20 天应判 WARN，实际: %+v", fs)
	}
}

func TestNodeCheckHealthyIsOK(t *testing.T) {
	st := baseState()
	st.Nodes = []NodeState{healthyNode()}
	fs := findingsFor(t, NodeCheck{}, st)
	for _, f := range fs {
		if f.Level == LevelFail {
			t.Fatalf("健康节点不该有 FAIL: %+v", f)
		}
	}
	if !has(fs, LevelOK, "CA 指纹属于集群 maas") {
		t.Fatalf("应给出归属确认: %+v", fs)
	}
}

func TestNodeCheckFlagsDualIdentityStore(t *testing.T) {
	st := baseState()
	n := healthyNode()
	n.Facts.IdentityStores = []string{"maas", "mlops"}
	st.Nodes = []NodeState{n}
	if fs := findingsFor(t, NodeCheck{}, st); !has(fs, LevelWarn, "双身份库") {
		t.Fatalf("存在双身份库应 WARN，实际: %+v", fs)
	}
}

func TestDualMembership(t *testing.T) {
	st := baseState()
	st.Clusters[1].Nodes = []corev1.Node{readyNode("cn-50", "192.168.3.50", "172.24.8.0/24")}
	if fs := findingsFor(t, DualMembershipCheck{}, st); !has(fs, LevelFail, "同时存在于集群") {
		t.Fatalf("同名节点双归属必须判 FAIL，实际: %+v", fs)
	}
}

func TestLocalHygiene(t *testing.T) {
	st := baseState()
	st.Local.DiskFreeMB = 100
	if fs := findingsFor(t, LocalHygieneCheck{}, st); !has(fs, LevelFail, "低于") {
		t.Fatalf("磁盘不足必须判 FAIL，实际: %+v", fs)
	}
}

// TestClusterHealthCheckFlagsMissingVersions 覆盖"版本字段全空"这一取值退化场景：
// 旧实现会因为 len(unique)!=1 走 else 分支，报出 "kubelet 版本分叉: "（列表为空）。
func TestClusterHealthCheckFlagsMissingVersions(t *testing.T) {
	st := baseState()
	n := readyNode("cn-50", "192.168.3.50", "172.24.8.0/24")
	n.Status.NodeInfo.KubeletVersion = ""
	n.Status.NodeInfo.ContainerRuntimeVersion = ""
	st.Clusters[0].Nodes = []corev1.Node{n}

	fs := findingsFor(t, ClusterHealthCheck{}, st)
	if !has(fs, LevelWarn, "读不到任何节点的 kubelet 版本") {
		t.Fatalf("读不到 kubelet 版本时必须给出明确结论，实际: %+v", fs)
	}
	if !has(fs, LevelWarn, "读不到任何节点的容器运行时版本") {
		t.Fatalf("读不到运行时版本时必须给出明确结论，实际: %+v", fs)
	}
	if has(fs, LevelWarn, "版本分叉") {
		t.Fatalf("读不到版本时不得报版本分叉（会给出空列表），实际: %+v", fs)
	}
}

func TestRunChecksSummaryAndExitSemantics(t *testing.T) {
	st := baseState()
	st.Nodes = []NodeState{healthyNode()}
	rep := RunChecks(st, DefaultChecks())
	if rep.HasFailure() {
		t.Fatalf("全绿场景不该有 FAIL: %+v", rep.Findings)
	}
	if rep.Summary.OK == 0 {
		t.Fatal("应产生 OK 结论")
	}
	st.Clusters[0].CAActual = fpMlops
	rep = RunChecks(st, DefaultChecks())
	if !rep.HasFailure() {
		t.Fatal("CA 漂移场景必须 HasFailure()=true")
	}
}

func TestControlPlaneHygieneFlagsTokenResidue(t *testing.T) {
	st := baseState()
	st.Clusters[0].TokenResidue = []string{"/root/tools/join-env-20261023.sh"}
	if fs := findingsFor(t, ControlPlaneHygieneCheck{}, st); !has(fs, LevelWarn, "明文 bootstrap token") {
		t.Fatalf("存在 token 残留必须 WARN，实际: %+v", fs)
	}
	st = baseState()
	if fs := findingsFor(t, ControlPlaneHygieneCheck{}, st); !has(fs, LevelOK, "无 join-env") {
		t.Fatalf("干净控制面应 OK，实际: %+v", fs)
	}
}
