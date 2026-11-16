package cluster

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func ds(namespace, name string) appsv1.DaemonSet {
	return appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

// TestGPUProviderDSNamesCoversAllNamespaces：NVIDIA GPU Operator 的 chart 默认装在自己的
// `gpu-operator` 命名空间（真机上 `gpu-operator/nvidia-cuda-validator` 就是这么来的），
// 裸 device plugin 则常在 `kube-system`。两种都必须算"有供给方"——这是一条风险告知，
// 说反了直接影响"要不要把 GPU 节点搬过去"的判断。
func TestGPUProviderDSNamesCoversAllNamespaces(t *testing.T) {
	got := gpuProviderDSNames([]appsv1.DaemonSet{
		ds("gpu-operator", "nvidia-device-plugin-daemonset"),
		ds("gpu-operator", "nvidia-operator-validator"),
		ds("gpu-operator", "nvidia-dcgm-exporter"),
		ds("kube-system", "nvidia-device-plugin-daemonset"),
		ds("kube-system", "kube-proxy"),
		ds("kube-system", "cilium"),
	})
	want := "gpu-operator/nvidia-dcgm-exporter,gpu-operator/nvidia-device-plugin-daemonset," +
		"gpu-operator/nvidia-operator-validator,kube-system/nvidia-device-plugin-daemonset"
	if strings.Join(got, ",") != want {
		t.Fatalf("should list GPU DaemonSets in all namespaces\ngot %v\nwant %s", got, want)
	}
}

// TestGPUCapacityNodeNames：allocatable 里有 nvidia.com/gpu 是"确实有 device plugin 注册成功"
// 的硬证据（见 Kubernetes Device Plugins 文档），用来兜底"供给方不叫这些名字"的情况。
// 资源名为 0 不算：那只是注册过、当前没有可用设备。
func TestGPUCapacityNodeNames(t *testing.T) {
	got := gpuCapacityNodeNames([]corev1.Node{
		gpuNode("g0001", "8"),
		gpuNode("g0002", "0"),
		{ObjectMeta: metav1.ObjectMeta{Name: "cpu03"}},
	})
	if strings.Join(got, ",") != "g0001(nvidia.com/gpu=8)" {
		t.Fatalf("only nodes that really advertise GPUs should be listed, got %v", got)
	}
}

func gpuNode(name, devices string) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{gpuResourceName: resource.MustParse(devices)},
		},
	}
}
