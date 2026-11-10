package move

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func pod(namespace, name string, phase corev1.PodPhase, ownerKind string) corev1.Pod {
	p := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status:     corev1.PodStatus{Phase: phase},
	}
	if ownerKind != "" {
		p.OwnerReferences = []metav1.OwnerReference{{Kind: ownerKind, Name: "owner"}}
	}
	return p
}

// TestClassifyNodePodsKeepsRealWorkloads：这三种才是"平移真的会打断"的负载。
func TestClassifyNodePodsKeepsRealWorkloads(t *testing.T) {
	got := classifyNodePods([]corev1.Pod{
		pod("kube-system", "coredns-84b58999b8-w2w2d", corev1.PodRunning, "ReplicaSet"),
		pod("vcluster-mlops", "kueue-controller-manager-54c9dd4486-gzhdg-x-kueue-sy-d02b617e79", corev1.PodRunning, "StatefulSet"),
		pod("gpu-operator", "nvidia-cuda-validator-dd96g", corev1.PodRunning, "Job"),
		pod("default", "还没被调度的裸 Pod", corev1.PodPending, ""),
	})
	want := "default/还没被调度的裸 Pod,gpu-operator/nvidia-cuda-validator-dd96g," +
		"kube-system/coredns-84b58999b8-w2w2d," +
		"vcluster-mlops/kueue-controller-manager-54c9dd4486-gzhdg-x-kueue-sy-d02b617e79"
	if strings.Join(got.Interrupting, ",") != want {
		t.Fatalf("应列出全部非 DaemonSet 活负载\n实际 %v\n期望 %s", got.Interrupting, want)
	}
	if len(got.Finished) != 0 {
		t.Fatalf("没有已终结的 Pod，不该有 Finished：%v", got.Finished)
	}
}

// TestClassifyNodePodsSkipsDaemonSetAndStatic：跟着节点走的（DaemonSet / 静态 Pod）与本工具
// 自己下发的 nginx-proxy 都不算打断。
func TestClassifyNodePodsSkipsDaemonSetAndStatic(t *testing.T) {
	got := classifyNodePods([]corev1.Pod{
		pod("kube-system", "cilium-abcde", corev1.PodRunning, "DaemonSet"),
		pod("kube-system", "kube-proxy-xyz", corev1.PodRunning, "Node"), // 静态 Pod（mirror）
		pod("kube-system", "nginx-proxy-g0008", corev1.PodRunning, ""),  // 本工具的节点代理
	})
	if len(got.Interrupting) != 0 || len(got.Finished) != 0 {
		t.Fatalf("DaemonSet / 静态 Pod / 自身代理都不该计入：%+v", got)
	}
}

// TestClassifyNodePodsIgnoresFinishedJobs 是真机上撞到的那个坑：
// GPU Operator 的 nvidia-cuda-validator 是**一次性 Job**，跑完 Completed 后 Pod 一直挂在节点上。
// 把它算成"会被打断的负载"，这台机器就永远过不了门禁，--force 于是变成习惯动作。
// 判据必须看 Pod 的 phase：已终结的不拦，但也不静默吞掉（列进 Finished）。
func TestClassifyNodePodsIgnoresFinishedJobs(t *testing.T) {
	got := classifyNodePods([]corev1.Pod{
		pod("gpu-operator", "nvidia-cuda-validator-dd96g", corev1.PodSucceeded, "Job"),
		pod("gpu-operator", "nvidia-plugin-validator-7b9fk", corev1.PodFailed, "Job"),
		// 同一个 Job 正在重跑：这个是真会打断的。
		pod("gpu-operator", "nvidia-cuda-validator-qqqqq", corev1.PodRunning, "Job"),
	})
	if strings.Join(got.Interrupting, ",") != "gpu-operator/nvidia-cuda-validator-qqqqq" {
		t.Fatalf("只有 Running 的那个 Job Pod 该拦，实际 %v", got.Interrupting)
	}
	want := "gpu-operator/nvidia-cuda-validator-dd96g,gpu-operator/nvidia-plugin-validator-7b9fk"
	if strings.Join(got.Finished, ",") != want {
		t.Fatalf("已终结的 Pod 要显式列出来，实际 %v", got.Finished)
	}
}
