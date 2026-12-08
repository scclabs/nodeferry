package hub

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// TestGPUWarningsForCases 逐条锁住 GPU 风险告知的判据：每条对应 requirements §H 的一行。
func TestGPUWarningsForCases(t *testing.T) {
	cases := []struct {
		name       string
		gpu        nodefacts.GPUFacts
		providerDS []string
		wantSub    string
	}{
		{"no GPU at all", nodefacts.GPUFacts{}, nil, ""},
		{"NVIDIA device but no driver", nodefacts.GPUFacts{PCIDevices: 2, Devices: 0}, nil, "driver is not installed"},
		{"GPU but no nvidia-smi", nodefacts.GPUFacts{Devices: 8, NvidiaSMI: ""}, nil, "no nvidia-smi"},
		{"driver installed by container", nodefacts.GPUFacts{Devices: 8, NvidiaSMI: "/usr/bin/nvidia-smi", DriverState: true}, nil, "driver was installed by a container"},
		{"MIG instances present", nodefacts.GPUFacts{Devices: 8, NvidiaSMI: "/usr/bin/nvidia-smi", MIGInstances: 3}, nil, "MIG instances present"},
		{"target has no GPU provider", nodefacts.GPUFacts{Devices: 8, NvidiaSMI: "/usr/bin/nvidia-smi"}, nil, "no GPU provider DaemonSet"},
		{"target has GPU provider", nodefacts.GPUFacts{Devices: 8, NvidiaSMI: "/usr/bin/nvidia-smi"}, []string{"gpu-operator/nvidia-device-plugin-daemonset"}, ""},
		{"runtime residue", nodefacts.GPUFacts{Devices: 8, NvidiaSMI: "/usr/bin/nvidia-smi", DeviceSockets: []string{"nvidia-gpu"}}, []string{"gpu-operator/nvidia-device-plugin-daemonset"}, "device-plugin socket"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := nodefacts.Facts{GPU: tc.gpu}
			warnings := gpuWarningsFor(f, tc.providerDS)
			joined := strings.Join(warnings, "; ")
			if tc.wantSub == "" {
				if len(warnings) != 0 {
					t.Fatalf("expected no warning, got: %v", warnings)
				}
				return
			}
			if !strings.Contains(joined, tc.wantSub) {
				t.Fatalf("warning should contain %q, got: %v", tc.wantSub, warnings)
			}
		})
	}
}
