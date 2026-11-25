package hub

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/scclabs/nodeferry/internal/contract"
)

type fakePods struct {
	pods []corev1.Pod
	err  error
}

func (f fakePods) PodsOnNode(context.Context, string) ([]corev1.Pod, error) { return f.pods, f.err }

func podNamed(ns, name string, phase corev1.PodPhase, owner string) corev1.Pod {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Status: corev1.PodStatus{Phase: phase}}
	if owner != "" {
		p.OwnerReferences = []metav1.OwnerReference{{Kind: owner, Name: "x"}}
	}
	return p
}

// workloadServer 造一个只带"源集群列 Pod"接缝的服务端；pods/err 决定它看到什么。
func workloadServer(pods []corev1.Pod, err error) *Server {
	return &Server{sourcePods: func(string) (podReader, error) { return fakePods{pods: pods, err: err}, nil }}
}

func TestWorkloadPodsFiltersDaemonSetAndEnded(t *testing.T) {
	pods := []corev1.Pod{
		podNamed("kube-system", "kube-proxy-abc", corev1.PodRunning, "DaemonSet"),
		podNamed("default", "done", corev1.PodSucceeded, ""),
		podNamed("default", "crashed", corev1.PodFailed, ""),
		podNamed("app", "web-1", corev1.PodRunning, "ReplicaSet"),
		podNamed("app", "pending", corev1.PodPending, ""),
	}
	got := workloadPods(pods)
	want := []string{"app/web-1", "app/pending"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("workloadPods = %v, want %v", got, want)
	}
}

func TestWorkloadPodsSkipsStaticMirrorPods(t *testing.T) {
	// 真机形态：nginx-proxy-<节点> 是静态 Pod，owner 为 Node，并带镜像注解。
	mirror := podNamed("kube-system", "nginx-proxy-cn-52", corev1.PodRunning, "Node")
	mirror.Annotations = map[string]string{"kubernetes.io/config.mirror": "01ddcad2081043f3fb0e9cb2168b329f"}
	web := podNamed("kueue-system", "kueue-controller-manager", corev1.PodRunning, "ReplicaSet")
	got := workloadPods([]corev1.Pod{mirror, web})
	if len(got) != 1 || got[0] != "kueue-system/kueue-controller-manager" {
		t.Fatalf("static pod must not count as workload; got %v", got)
	}
}

func TestWorkloadStopCases(t *testing.T) {
	ctx := context.Background()
	cutoverBatch := func(allow bool) *batch {
		return &batch{spec: BatchSpec{FromCluster: "src", AllowWorkloads: allow}}
	}
	node := batchNode{Name: "cn-52", MachineID: "m1"}
	web := podNamed("app", "web-1", corev1.PodRunning, "ReplicaSet")
	ds := podNamed("kube-system", "kube-proxy", corev1.PodRunning, "DaemonSet")

	t.Run("no workloads passes", func(t *testing.T) {
		stop, busy := workloadServer([]corev1.Pod{ds}, nil).workloadStop(ctx, cutoverBatch(false), node, contract.ActionCutover)
		if stop != nil || len(busy) != 0 {
			t.Fatalf("expected pass, got stop=%+v busy=%v", stop, busy)
		}
	})

	t.Run("workload skips by default and lists pods", func(t *testing.T) {
		stop, busy := workloadServer([]corev1.Pod{web}, nil).workloadStop(ctx, cutoverBatch(false), node, contract.ActionCutover)
		if stop == nil || stop.Outcome != outcomeSkipped {
			t.Fatalf("expected skipped stop, got %+v", stop)
		}
		if !strings.Contains(stop.Reason, "app/web-1") || !strings.Contains(stop.Reason, "--allow-workloads") {
			t.Fatalf("reason must name the pod and the override flag, got %q", stop.Reason)
		}
		if len(busy) != 1 {
			t.Fatalf("busy = %v, want one pod", busy)
		}
	})

	t.Run("allow_workloads lets it through and records pods for audit", func(t *testing.T) {
		stop, busy := workloadServer([]corev1.Pod{web}, nil).workloadStop(ctx, cutoverBatch(true), node, contract.ActionCutover)
		if stop != nil {
			t.Fatalf("allow_workloads must not block, got %+v", stop)
		}
		if len(busy) != 1 || busy[0] != "app/web-1" {
			t.Fatalf("busy = %v, want [app/web-1] for audit", busy)
		}
	})

	t.Run("listing error fails closed", func(t *testing.T) {
		stop, _ := workloadServer(nil, errors.New("apiserver down")).workloadStop(ctx, cutoverBatch(false), node, contract.ActionCutover)
		if stop == nil || stop.Outcome != outcomeFailed || !strings.Contains(stop.Reason, "fail closed") {
			t.Fatalf("expected failed (fail closed), got %+v", stop)
		}
	})

	t.Run("unavailable source client fails closed", func(t *testing.T) {
		s := &Server{sourcePods: func(string) (podReader, error) { return nil, errors.New("no kubeconfig") }}
		stop, _ := s.workloadStop(ctx, cutoverBatch(false), node, contract.ActionCutover)
		if stop == nil || stop.Outcome != outcomeFailed {
			t.Fatalf("expected failed, got %+v", stop)
		}
	})

	t.Run("empty node name fails closed", func(t *testing.T) {
		stop, _ := workloadServer(nil, nil).workloadStop(ctx, cutoverBatch(false), batchNode{MachineID: "m1"}, contract.ActionCutover)
		if stop == nil || stop.Outcome != outcomeFailed {
			t.Fatalf("expected failed for empty name, got %+v", stop)
		}
	})
}
