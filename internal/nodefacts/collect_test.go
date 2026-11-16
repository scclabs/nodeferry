package nodefacts

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 本文件的测试姿势是设计意图本身：**真实的临时文件系统 + 假命令**。
// 节点的现场（文件、目录、符号链接、权限位）用 os 原语在 Root 下真实地造出来，
// 只有命令 stdout 用一张按 `name + args` 索引的表预置。这样"读文件"那条路的语义由操作系统
// 保证，测试只需要把"命令说什么"钉死；断言写死期望值，不与旧脚本做任何对照。

// cmdResult 是一条假命令的结果：out 是 stdout，err 非 nil 表示退出码非零（stdout 仍有效）。
type cmdResult struct {
	out string
	err error
}

// fakeNode 是一台假节点：Root 下的真实节点现场 + 脚本化命令表 + LookPath 表。
type fakeNode struct {
	t     *testing.T
	root  string
	cmds  map[string]cmdResult
	paths map[string]string
}

func newFakeNode(t *testing.T) *fakeNode {
	t.Helper()
	// 根规范化理由同 env_test.go：stripRoot 是字符串前缀裁剪，不能让 macOS 的 /var -> /private/var
	// 把 PkiLayout 之类的断言搞成"偶然带前缀"。
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("failed to resolve temp root: %v", err)
	}
	return &fakeNode{t: t, root: root, cmds: map[string]cmdResult{}, paths: map[string]string{}}
}

func (n *fakeNode) write(path, content string) { mustWrite(n.t, n.root, path, content) }
func (n *fakeNode) mkdir(path string)          { mustMkdir(n.t, n.root, path) }
func (n *fakeNode) symlink(target, link string) {
	mustSymlink(n.t, n.root, target, link)
}

// exec 造一个可执行文件（内容不重要，执行位才是被断言的东西）。
func (n *fakeNode) exec(path string) {
	n.write(path, "#!/bin/sh\n")
	mustChmod(n.t, n.root, path, 0o755)
}

// cmd 预置一条命令的 stdout；err 非 nil 表示非零退出。
// key 就是 `name + " " + strings.Join(args, " ")`，写全参数是为了让"参数拼错"直接暴露（未预置 → 报错）。
func (n *fakeNode) cmd(key, out string, err error) {
	n.cmds[key] = cmdResult{out: out, err: err}
}

// hasPath 声明 LookPath 能找到某个命令（等价 `command -v` 命中）。
func (n *fakeNode) hasPath(name, path string) { n.paths[name] = path }

func (n *fakeNode) env() *Env {
	return &Env{
		Root: n.root,
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			key := strings.TrimSpace(name + " " + strings.Join(args, " "))
			res, ok := n.cmds[key]
			if !ok {
				// 没预置的命令一律当成"这台机器上没有它"：宁可让事实留空，
				// 也不要让某个测试忘了预置命令、结果静默拿到空串而看起来一切正常。
				return "", fmt.Errorf("fake node: command %q not preset", key)
			}
			return res.out, res.err
		},
		LookPath: func(name string) (string, error) {
			if p, ok := n.paths[name]; ok {
				return p, nil
			}
			return "", errors.New("not found")
		},
	}
}

func (n *fakeNode) collect(opts Options) Facts {
	n.t.Helper()
	f, err := CollectFacts(context.Background(), n.env(), opts)
	if err != nil {
		n.t.Fatalf("CollectFacts failed unexpectedly: %v", err)
	}
	return f
}

// clientCertPEM 造一张 kubelet 客户端证书：CN 与 NotAfter 都是断言对象。
func clientCertPEM(t *testing.T, cn string, notAfter time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// buildFullGPUNode 造一台"齐全的 GPU 节点"：证书、kubelet 配置、镜像加速、CNI、GPU 现场全都在。
// 这里刻意用**字面路径**而不是 collect.go 里的常量：常量写错时，测试必须能当场发现。
func buildFullGPUNode(t *testing.T) (*fakeNode, []byte) {

	node := newFakeNode(t)

	// --- 集群身份 ---
	caPEM := selfSignedCA(t)
	node.write("/etc/kubernetes/ssl/ca.crt", string(caPEM))
	node.write("/etc/kubernetes/kubelet.conf", "# written by kubeadm\nserver: https://localhost:6443\n")
	node.write("/etc/kubernetes/bootstrap-kubelet.conf", "apiVersion: v1\n")
	node.write("/var/lib/kubelet/pki/kubelet-client-current.pem",
		string(clientCertPEM(t, "system:node:gpu-1", time.Now().Truncate(time.Second).Add(30*24*time.Hour+time.Minute))))
	node.mkdir("/etc/kubernetes-identities")
	node.write("/etc/kubernetes-identities/kubelet.kubeconfig", "apiVersion: v1\n")
	node.mkdir("/etc/kubernetes-identities/extra")
	// kubespray 现场：/etc/kubernetes/pki 是指向 ssl 的符号链接。
	node.mkdir("/etc/kubernetes/ssl")
	node.symlink("/etc/kubernetes/ssl", "/etc/kubernetes/pki")

	// --- kubelet 配置 ---
	node.write("/etc/kubernetes/kubelet-config.yaml", strings.Join([]string{
		"apiVersion: kubelet.config.k8s.io/v1beta1",
		"clientCAFile: /etc/kubernetes/ssl/ca.crt",
		"cgroupDriver: systemd",
		"protectKernelDefaults: true",
		"serverTLSBootstrap: false",
		"",
	}, "\n"))
	node.write("/etc/kubernetes/kubelet.env", "KUBELET_EXTRA_ARGS=--node-labels=gpu=true\n")

	// --- containerd / 运行时 / 镜像加速 ---
	node.write("/etc/containerd/config.toml", strings.Join([]string{
		`version = 2`,
		`root = "/var/lib/containerd"`,
		`[plugins."io.containerd.grpc.v1.cri"]`,
		`  sandbox_image = "registry.k8s.io/pause:3.9"`,
		`  [plugins."io.containerd.grpc.v1.cri".registry]`,
		`    config_path = "/etc/containerd/certs.d"`,
		`  [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]`,
		`    runtime_type = "io.containerd.runc.v2"`,
		`    BinaryName = "/usr/local/bin/runc"`,
		`SystemdCgroup = true`,
		"",
	}, "\n"))
	node.exec("/usr/local/bin/runc")
	// 被引用的 registry 前缀是 sandbox 与代理镜像的 registry.k8s.io：它必须有 hosts.toml。
	node.write("/etc/containerd/certs.d/registry.k8s.io/hosts.toml", "server = \"https://mirror.example.com\"\n")

	// --- 本地 API 代理 ---
	// 清单按真实形态写：`image:` 必须是行首第一个 token（采集取的是行内第 2 个字段），
	// 不能写成 `- image: ...`——那样取到的是 "image:" 本身。
	node.write("/etc/kubernetes/manifests/nginx-proxy.yml", strings.Join([]string{
		"spec:",
		"  containers:",
		"    - name: nginx-proxy",
		"      image: registry.k8s.io/pause:3.9",
		"",
	}, "\n"))
	node.write("/etc/nginx/nginx.conf", strings.Join([]string{
		"events {}",
		"http {",
		"    upstream kube_apiserver {",
		"        server 10.0.0.5:6443;",
		"        server 10.0.0.4:6443;",
		"        server 10.0.0.5:6443;",
		"    }",
		"    server {",
		"        listen 80;",
		"        server_name _;",
		"    }",
		"    server {",
		"        listen 443 ssl;",
		"        server 10.0.0.9:443;",
		"    }",
		"}",
		"",
	}, "\n"))

	// --- CNI ---
	node.write("/opt/cni/bin/loopback", "")
	node.write("/opt/cni/bin/bridge", "")
	node.mkdir("/etc/cni/net.d")

	// --- GPU 现场 ---
	node.write("/dev/nvidia0", "")
	node.write("/dev/nvidia1", "")
	node.write("/dev/nvidiactl", "") // 名字里没有数字：不该算进 /dev/nvidia[0-9]*
	node.write("/run/nvidia/nvidia-driver.state", "installed\n")
	node.write("/sys/module/nvidia/refcnt", "3\n")
	node.write("/var/lib/kubelet/device-plugins/kubelet.sock", "")
	node.write("/var/lib/kubelet/device-plugins/nvidia.sock", "")
	node.write("/etc/containerd/conf.d/99-nvidia.toml", "")
	node.write("/etc/nvidia-container-runtime/config.toml", "")
	node.mkdir("/etc/cdi")
	node.mkdir("/var/run/cdi")

	// --- 假命令表 ---
	node.cmd("hostname", "gpu-1\n", nil)
	node.cmd("systemctl is-active kubelet", "active\n", nil)
	node.cmd("df -Pm /", "Filesystem 1M-blocks Used Available Capacity Mounted on\n/dev/sda1 102400 40000 62400 40% /\n", nil)
	node.cmd("du -sm /opt/nodeferry/tools/staging", "512\t/opt/nodeferry/tools/staging\n", nil)
	node.cmd("kubelet --version", "Kubernetes v1.36.4\n", nil)
	node.cmd("containerd --version", "containerd github.com/containerd/containerd v1.7.20\n", nil)
	node.cmd("runc --version", "runc version 1.1.12\ncommit: 4f9d1a2c\n", nil)
	node.cmd("stat -fc %T /sys/fs/cgroup", "cgroup2fs\n", nil)
	node.cmd("uname -r", "5.15.0-91-generic\n", nil)
	node.cmd("swapon --show=NAME --noheadings", "/dev/sda2\n\n/dev/sdb1\n", nil)
	node.cmd("getent hosts gpu-1", "10.0.0.11 gpu-1\n", nil)
	node.cmd("systemctl is-active containerd", "active\n", nil)
	node.cmd("systemctl is-enabled containerd", "enabled\n", nil)
	node.cmd("kubeadm version -o short", "v1.36.4\n", nil)
	node.cmd("systemctl cat kubelet",
		"# /lib/systemd/system/kubelet.service\nExecStart=/usr/bin/kubelet $KUBELET_KUBECONFIG_ARGS\n", nil)
	node.cmd("lspci -nn", strings.Join([]string{
		"01:00.0 VGA compatible controller [0300]: NVIDIA Corporation GA102 [10de:2204]",
		"02:00.0 3D controller [0302]: NVIDIA Corporation GA102 [10de:2231]",
		"",
	}, "\n"), nil)
	node.cmd("nvidia-smi --query-gpu=driver_version --format=csv,noheader", "535.104.05\n", nil)
	node.cmd("nvidia-smi -L", "GPU 0: NVIDIA A10 (UUID: GPU-aaa)\n  MIG 1g.5gb Device 0: (UUID: MIG-bbb)\n", nil)
	node.cmd("crictl -r unix:///run/containerd/containerd.sock inspecti registry.k8s.io/pause:3.9", "{}\n", nil)
	node.cmd("sysctl -n net.ipv4.ip_forward", "1\n", nil)
	node.cmd("sysctl -n vm.overcommit_memory", "1\n", nil)
	// 其余内核参数故意不预置：取不到就留空串，而不是让采集失败。

	node.hasPath("swapon", "/sbin/swapon")
	node.hasPath("nft", "/usr/sbin/nft")
	node.hasPath("crictl", "/usr/local/bin/crictl")
	node.hasPath("nvidia-smi", "/usr/bin/nvidia-smi")

	return node, caPEM
}

func TestCollectFactsFullGPUNode(t *testing.T) {
	node, caPEM := buildFullGPUNode(t)
	host := "10.0.0.9"

	f := node.collect(Options{Host: host, ToolsDir: "/opt/nodeferry/tools"})

	if f.Host != host {
		t.Fatalf("Host = %q, want opts.Host passed through as-is", f.Host)
	}
	if f.CollectedAt.IsZero() {
		t.Fatal("CollectedAt should not be zero: the report must show when it was collected")
	}
	if f.Hostname != "gpu-1" {
		t.Fatalf("Hostname = %q, want gpu-1", f.Hostname)
	}
	if f.KubeletState != "active" {
		t.Fatalf("KubeletState = %q, want active", f.KubeletState)
	}
	if f.DiskFreeMB != 62400 {
		t.Fatalf("DiskFreeMB = %d, want df column 4 = 62400", f.DiskFreeMB)
	}
	if f.StagingMB != 512 {
		t.Fatalf("StagingMB = %d, want du column 1 = 512", f.StagingMB)
	}
	if got := strings.Join(sortedCopy(f.IdentityStores), ","); got != "extra,kubelet.kubeconfig" {
		t.Fatalf("IdentityStores = %v, want two entry names", f.IdentityStores)
	}

	// CA 指纹独立算一遍：固定的是"读文件 → 解析 → 公钥 sha256"整条链路的结果。
	wantFP, err := FingerprintFromCertPEM(caPEM)
	if err != nil {
		t.Fatalf("failed to compute CA fingerprint independently: %v", err)
	}
	if f.CAFingerprint != wantFP {
		t.Fatalf("CAFingerprint = %q, want %q", f.CAFingerprint, wantFP)
	}

	if !f.KubeletConf {
		t.Fatal("KubeletConf should be true (kubelet.conf present)")
	}
	if !f.BootstrapKubeletConf {
		t.Fatal("BootstrapKubeletConf should be true (leftover bootstrap is an important signal and must not be missed)")
	}
	// 客户端证书：NotAfter/CN 来自证书本身，CertDaysLeft 由 NotAfter 推出。
	// 造证书时多给了 1 分钟，避开"截断到秒后离 30 天差几纳秒、整数天数掉到 29"的边界。
	if f.ClientCertCN != "system:node:gpu-1" {
		t.Fatalf("ClientCertCN = %q, want system:node:gpu-1", f.ClientCertCN)
	}
	if f.ClientCertNotAfter.IsZero() {
		t.Fatal("ClientCertNotAfter should not be zero")
	}
	if !f.ClientCertNotAfter.After(time.Now()) {
		t.Fatalf("ClientCertNotAfter = %v, want a time in the future", f.ClientCertNotAfter)
	}
	if f.CertDaysLeft != 30 {
		t.Fatalf("CertDaysLeft = %d, want 30", f.CertDaysLeft)
	}
	if delta := f.ClientCertNotAfter.Sub(time.Now().Add(30 * 24 * time.Hour)); delta > 2*time.Minute || delta < -2*time.Minute {
		t.Fatalf("ClientCertNotAfter differs from the preset +30 days by %v; the certificate may not have been read back correctly", delta)
	}

	// 上游只认 6443：80/443 混进来会让"代理指向哪个集群"失去意义；重复项要去掉、结果要排序。
	if got := strings.Join(f.ProxyUpstreams, ","); got != "10.0.0.4,10.0.0.5" {
		t.Fatalf("ProxyUpstreams = %v, want sorted and deduplicated [10.0.0.4 10.0.0.5]", f.ProxyUpstreams)
	}
	if f.KubeletServer != "https://localhost:6443" {
		t.Fatalf("KubeletServer = %q, want https://localhost:6443", f.KubeletServer)
	}
	if f.KubeletVersion != "v1.36.4" {
		t.Fatalf("KubeletVersion = %q, want v1.36.4", f.KubeletVersion)
	}
	if f.ContainerdVersion != "v1.7.20" {
		t.Fatalf("ContainerdVersion = %q, want v1.7.20", f.ContainerdVersion)
	}
	if f.RuncVersion != "1.1.12" {
		t.Fatalf("RuncVersion = %q, want 1.1.12", f.RuncVersion)
	}

	// ---- EnvFacts ----
	e := f.Env
	if e.CgroupVersion != "cgroup2fs" {
		t.Fatalf("CgroupVersion = %q, want cgroup2fs", e.CgroupVersion)
	}
	if e.KernelRelease != "5.15.0-91-generic" {
		t.Fatalf("KernelRelease = %q, want 5.15.0-91-generic", e.KernelRelease)
	}
	if e.SwapOn != 2 {
		t.Fatalf("SwapOn = %d, want 2 non-empty lines counted", e.SwapOn)
	}
	if !e.NftOK {
		t.Fatal("NftOK should be true (LookPath hits nft)")
	}
	if !e.HostResolvable {
		t.Fatal("HostResolvable should be true (getent hosts exit code is 0)")
	}
	if len(e.Sysctl) != 10 {
		t.Fatalf("Sysctl has %d entries, want the 10 gate kernel parameters covered", len(e.Sysctl))
	}
	if e.Sysctl["net.ipv4.ip_forward"] != "1" || e.Sysctl["vm.overcommit_memory"] != "1" {
		t.Fatalf("Sysctl values wrong: %v", e.Sysctl)
	}
	// 取不到的内核参数留空串（由上层按"期望 vs 实际"判 FAIL），不能悄悄变成某个默认值。
	if got := e.Sysctl["kernel.panic"]; got != "" {
		t.Fatalf("uncovered kernel parameter = %q, want empty string", got)
	}
	if !e.ContainerdActive || !e.ContainerdEnabled {
		t.Fatalf("ContainerdActive/Enabled = %v/%v, want both true", e.ContainerdActive, e.ContainerdEnabled)
	}
	if !e.ContainerdSystemdCgroup {
		t.Fatal("ContainerdSystemdCgroup should be true (SystemdCgroup = true in config)")
	}
	if e.ContainerdConfigPath != "/etc/containerd/certs.d" {
		t.Fatalf("ContainerdConfigPath = %q, want /etc/containerd/certs.d", e.ContainerdConfigPath)
	}
	if e.ContainerdSandbox != "registry.k8s.io/pause:3.9" {
		t.Fatalf("ContainerdSandbox = %q, want registry.k8s.io/pause:3.9", e.ContainerdSandbox)
	}
	if e.ContainerdRunc != "/usr/local/bin/runc" {
		t.Fatalf("ContainerdRunc = %q, want /usr/local/bin/runc", e.ContainerdRunc)
	}
	// RuncOK 是"配置里写了 runc"和"runc 真的可执行"两件事的合取。
	if !e.RuncOK {
		t.Fatal("RuncOK should be true (the file BinaryName points to has the execute bit)")
	}
	if !e.RegistryMirror {
		t.Fatal("RegistryMirror should be true (hosts.toml present under the referenced registry.k8s.io)")
	}
	if got := strings.Join(sortedCopy(e.CNIBins), ","); got != "bridge,loopback" {
		t.Fatalf("CNIBins = %v, want bridge and loopback", e.CNIBins)
	}
	if !e.CNIConfDir {
		t.Fatal("CNIConfDir should be true")
	}
	if !e.ProxyManifest {
		t.Fatal("ProxyManifest should be true")
	}
	if e.ProxyImage != "registry.k8s.io/pause:3.9" {
		t.Fatalf("ProxyImage = %q, want registry.k8s.io/pause:3.9 read from the manifest", e.ProxyImage)
	}
	if e.ProxyImageLocal != "1" {
		t.Fatalf("ProxyImageLocal = %q, want 1 (crictl inspecti succeeded)", e.ProxyImageLocal)
	}
	if e.KubeadmVersion != "v1.36.4" {
		t.Fatalf("KubeadmVersion = %q, want v1.36.4", e.KubeadmVersion)
	}
	if e.KubeletUnitBin != "/usr/bin/kubelet" {
		t.Fatalf("KubeletUnitBin = %q, want /usr/bin/kubelet", e.KubeletUnitBin)
	}
	if !e.KubeletEnv || !e.KubeletConfig {
		t.Fatalf("KubeletEnv/KubeletConfig = %v/%v, want both true", e.KubeletEnv, e.KubeletConfig)
	}
	if e.KubeletClientCAFile != "/etc/kubernetes/ssl/ca.crt" {
		t.Fatalf("KubeletClientCAFile = %q, want /etc/kubernetes/ssl/ca.crt", e.KubeletClientCAFile)
	}
	if e.KubeletCgroupDriver != "systemd" {
		t.Fatalf("KubeletCgroupDriver = %q, want systemd", e.KubeletCgroupDriver)
	}
	if !e.ProtectKernelDefaults {
		t.Fatal("ProtectKernelDefaults should be true")
	}
	if e.ServerTLSBootstrap {
		t.Fatal("ServerTLSBootstrap should be false (explicitly set to false in config)")
	}
	if e.PkiLayout != "/etc/kubernetes/ssl" {
		t.Fatalf("PkiLayout = %q, want /etc/kubernetes/ssl after resolving symlinks", e.PkiLayout)
	}

	// ---- GPUFacts ----
	g := f.GPU
	if g.Devices != 2 {
		t.Fatalf("Devices = %d, want 2 (nvidiactl should not match nvidia[0-9]*)", g.Devices)
	}
	if g.PCIDevices != 2 {
		t.Fatalf("PCIDevices = %d, want 2", g.PCIDevices)
	}
	if g.NvidiaSMI != "/usr/bin/nvidia-smi" {
		t.Fatalf("NvidiaSMI = %q, want /usr/bin/nvidia-smi from LookPath", g.NvidiaSMI)
	}
	if g.DriverVersion != "535.104.05" {
		t.Fatalf("DriverVersion = %q, want 535.104.05", g.DriverVersion)
	}
	if g.MIGInstances != 1 {
		t.Fatalf("MIGInstances = %d, want 1", g.MIGInstances)
	}
	if !g.DriverState {
		t.Fatal("DriverState should be true (/run/nvidia/nvidia-driver.state present)")
	}
	if g.DriverRefcnt != "3" {
		t.Fatalf("DriverRefcnt = %q, want 3", g.DriverRefcnt)
	}
	if got := strings.Join(sortedCopy(g.DeviceSockets), ","); got != "kubelet.sock,nvidia.sock" {
		t.Fatalf("DeviceSockets = %v, want two socket names", g.DeviceSockets)
	}
	if !g.NvidiaDropin || !g.NvidiaRuntimeTOML {
		t.Fatalf("NvidiaDropin/NvidiaRuntimeTOML = %v/%v, want both true", g.NvidiaDropin, g.NvidiaRuntimeTOML)
	}
	if got := strings.Join(g.CDIDirs, ","); got != "/etc/cdi,/var/run/cdi" {
		t.Fatalf("CDIDirs = %v, want two directories in fixed order", g.CDIDirs)
	}
}

func TestCollectFactsPlainNodeWithoutGPU(t *testing.T) {
	node := newFakeNode(t)
	node.cmd("hostname", "plain-1\n", nil)
	// unit 不存在时的典型形状：退出码非零、stdout 为空。
	node.cmd("systemctl is-active kubelet", "", errors.New("exit status 4"))

	f := node.collect(Options{Host: "10.0.0.2", ToolsDir: "/opt/nodeferry/tools"})

	// 普通节点上这些"零值/空值"本身就是结论：没有 GPU、没有 kubelet 配置、没有镜像加速。
	// 这里不 panic、不报错、也不许把"取不到"写成某个看似正常的默认值。
	if f.Hostname != "plain-1" {
		t.Fatalf("Hostname = %q, want plain-1", f.Hostname)
	}
	if f.KubeletState != "unknown" {
		t.Fatalf("KubeletState = %q, want unknown (empty stdout must not be taken as a confirmed inactive)", f.KubeletState)
	}
	// 量不到就是 -1（未知），不是 0：0 在报告里长得像"磁盘满了"，会把人往错误的方向引。
	if f.DiskFreeMB != -1 || f.StagingMB != -1 {
		t.Fatalf("DiskFreeMB/StagingMB = %d/%d, want both -1 (no df/du in the command table)", f.DiskFreeMB, f.StagingMB)
	}
	if len(f.IdentityStores) != 0 {
		t.Fatalf("IdentityStores = %v, want empty", f.IdentityStores)
	}
	if f.CAFingerprint != "" {
		t.Fatalf("CAFingerprint = %q, want empty (left blank without ca.crt; the caller reports FAIL)", f.CAFingerprint)
	}
	if f.KubeletConf || f.BootstrapKubeletConf {
		t.Fatal("KubeletConf/BootstrapKubeletConf should be false")
	}
	if !f.ClientCertNotAfter.IsZero() || f.ClientCertCN != "" || f.CertDaysLeft != 0 {
		t.Fatalf("client certificate fields should be zero, got %v/%q/%d", f.ClientCertNotAfter, f.ClientCertCN, f.CertDaysLeft)
	}
	if len(f.ProxyUpstreams) != 0 {
		t.Fatalf("ProxyUpstreams = %v, want empty", f.ProxyUpstreams)
	}
	if f.KubeletServer != "" || f.KubeletVersion != "" || f.ContainerdVersion != "" || f.RuncVersion != "" {
		t.Fatalf("version/server fields should be empty strings: %q %q %q %q",
			f.KubeletServer, f.KubeletVersion, f.ContainerdVersion, f.RuncVersion)
	}

	e := f.Env
	// 没有任何被引用的镜像 → 证明不了镜像加速就绪，必须是 false 而不是"恰好没有缺失的 hosts.toml"。
	if e.RegistryMirror {
		t.Fatal("RegistryMirror should be false (none of the referenced images can be read)")
	}
	if e.ContainerdActive || e.ContainerdEnabled || e.ContainerdSystemdCgroup {
		t.Fatalf("containerd tri-state should be false: %v/%v/%v", e.ContainerdActive, e.ContainerdEnabled, e.ContainerdSystemdCgroup)
	}
	if e.ContainerdConfigPath != "" || e.ContainerdSandbox != "" || e.ContainerdRunc != "" {
		t.Fatalf("containerd config fields should be empty strings: %q/%q/%q", e.ContainerdConfigPath, e.ContainerdSandbox, e.ContainerdRunc)
	}
	if e.RuncOK {
		t.Fatal("RuncOK should be false")
	}
	if len(e.CNIBins) != 0 || e.CNIConfDir || e.ProxyManifest || e.ProxyImage != "" || e.ProxyImageLocal != "" {
		t.Fatalf("CNI/proxy fields should be zero values: %v %v %v %q %q", e.CNIBins, e.CNIConfDir, e.ProxyManifest, e.ProxyImage, e.ProxyImageLocal)
	}
	if e.KubeletConfig || e.KubeletEnv || e.KubeletClientCAFile != "" || e.KubeletCgroupDriver != "" {
		t.Fatalf("kubelet config fields should be zero values: %v %v %q %q",
			e.KubeletConfig, e.KubeletEnv, e.KubeletClientCAFile, e.KubeletCgroupDriver)
	}
	if e.ProtectKernelDefaults || e.ServerTLSBootstrap {
		t.Fatal("kubelet boolean fields should be false")
	}
	if e.PkiLayout != "" {
		t.Fatalf("PkiLayout = %q, want empty string (symlink does not exist)", e.PkiLayout)
	}
	// 没有 swapon 命令时必须 -1：0 的含义是"确认没开 swap"，判不了不能伪装成没问题。
	if e.SwapOn != -1 {
		t.Fatalf("SwapOn = %d, want -1 (no swapon command → unknown)", e.SwapOn)
	}
	if e.NftOK || e.HostResolvable {
		t.Fatal("NftOK/HostResolvable should be false")
	}
	if len(e.Sysctl) != 10 {
		t.Fatalf("Sysctl has %d entries, want the 10 keys still covered (values may be empty)", len(e.Sysctl))
	}

	g := f.GPU
	if g.Devices != 0 || g.PCIDevices != 0 || g.MIGInstances != 0 {
		t.Fatalf("GPU counts should be 0: %d/%d/%d", g.Devices, g.PCIDevices, g.MIGInstances)
	}
	if g.NvidiaSMI != "" || g.DriverVersion != "" || g.DriverRefcnt != "" {
		t.Fatalf("GPU string fields should be empty strings: %q/%q/%q", g.NvidiaSMI, g.DriverVersion, g.DriverRefcnt)
	}
	if g.DriverState || g.NvidiaDropin || g.NvidiaRuntimeTOML {
		t.Fatal("GPU boolean fields should be false")
	}
	if len(g.DeviceSockets) != 0 || len(g.CDIDirs) != 0 {
		t.Fatalf("DeviceSockets/CDIDirs = %v/%v, want empty", g.DeviceSockets, g.CDIDirs)
	}
}

func TestSwapDevicesThreeState(t *testing.T) {
	tests := []struct {
		name      string
		hasSwapon bool
		out       string
		want      int
	}{
		{"without a swapon command the result is unknown, must be -1 not 0", false, "/dev/sda2\n", -1},
		{"with swapon, count non-empty lines", true, "/dev/sda2\n/dev/sdb1\n", 2},
		{"empty lines are not devices", true, "/dev/sda2\n\n\n", 1},
		{"0 only when swap is confirmed off", true, "\n", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := &Env{Run: func(_ context.Context, _ string, _ ...string) (string, error) {
				return tc.out, nil
			}}
			if tc.hasSwapon {
				env.LookPath = func(string) (string, error) { return "/sbin/swapon", nil }
			}
			if got := swapDevices(context.Background(), env); got != tc.want {
				t.Fatalf("swapDevices = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestProxyImageLocal(t *testing.T) {
	const image = "registry.k8s.io/pause:3.9"

	newEnv := func(hasCrictl bool, inspectiErr error, images string) *Env {
		env := &Env{Run: func(_ context.Context, name string, args ...string) (string, error) {
			key := name + " " + strings.Join(args, " ")
			switch {
			case strings.Contains(key, "inspecti"):
				return "", inspectiErr
			case strings.HasSuffix(key, "images"):
				return images, nil
			default:
				return "", errors.New("unexpected command")
			}
		}}
		if hasCrictl {
			env.LookPath = func(string) (string, error) { return "/usr/local/bin/crictl", nil }
		}
		return env
	}
	ctx := context.Background()

	tests := []struct {
		name  string
		env   *Env
		image string
		want  string
	}{
		{"empty string when no image could be read", newEnv(false, nil, ""), "", ""},
		{"without crictl the result is unknown, not 0", newEnv(false, errors.New("x"), ""), image, "unknown"},
		{"successful inspecti means the image is local", newEnv(true, nil, ""), image, "1"},
		// 退一步的判据是在 `crictl images` 的整块文本里找镜像基名（含 tag），
		// 所以这条输出必须真的含有 "pause:3.9" 这一段。
		{"when inspecti fails, fall back to searching images by name", newEnv(true, errors.New("x"), "IMAGE TAG SIZE\nregistry.k8s.io/pause:3.9 sha256:abc 3.9MB\n"), image, "1"},
		{"not found in images means not local", newEnv(true, errors.New("x"), "IMAGE TAG SIZE\nquay.io/foo/bar 1.0 zzz\n"), image, "0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := proxyImageLocal(ctx, tc.env, tc.image); got != tc.want {
				t.Fatalf("proxyImageLocal = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNginxUpstreamsOnly6443SortedAndDeduped(t *testing.T) {
	tests := []struct {
		name string
		conf string
		want string
	}{
		{
			name: "only accept 6443, dedupe and sort",
			conf: strings.Join([]string{
				"upstream kube_apiserver {",
				"    server 10.0.0.5:6443;",
				"    server 10.0.0.4:6443;",
				"    server 10.0.0.5:6443;",
				"}",
				"server {",
				"    listen 80;",
				"    server_name _;",
				"}",
				"server {",
				"    listen 443 ssl;",
				"    server 10.0.0.9:443;",
				"}",
				"",
			}, "\n"),
			want: "10.0.0.4,10.0.0.5",
		},
		{
			name: "server lines on 80/443 are not upstreams",
			conf: "server {\n    listen 80;\n    server 10.0.0.9:443;\n    server 10.0.0.9:80;\n}\n",
			want: "",
		},
		{name: "empty when config file does not exist", conf: "", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			node := newFakeNode(t)
			// conf 留空时故意不落盘：同时覆盖"文件不存在"这条边界。
			if tc.conf != "" {
				node.write("/etc/nginx/nginx.conf", tc.conf)
			}
			got := nginxUpstreams(node.env())
			if strings.Join(got, ",") != tc.want {
				t.Fatalf("nginxUpstreams = %v, want %q", got, tc.want)
			}
		})
	}
}

func TestRegistryPrefix(t *testing.T) {
	// 这张表就是"镜像加速判据"的地基：前缀判错，就会去检查一个根本不存在的目录
	// （假阴性、整批硬失败），或者漏检真正会被拉取的 registry（假阳性、卡在不可逆窗口）。
	tests := []struct {
		image string
		want  string
	}{
		{"registry.k8s.io/pause:3.9", "registry.k8s.io"},
		{"nvcr.io/x/y", "nvcr.io"},
		{"localhost:5000/pause", "localhost:5000"},
		{"localhost/pause", "localhost"},
		{"docker.io/library/pause", "docker.io"},
		{"pause:3.9", "docker.io"},
		{"myregistry/pause", "docker.io"},
		{"", ""},
	}
	for _, tc := range tests {
		t.Run(tc.image, func(t *testing.T) {
			if got := registryPrefix(tc.image); got != tc.want {
				t.Fatalf("registryPrefix(%q) = %q, want %q", tc.image, got, tc.want)
			}
		})
	}
}

func TestRegistryMirrorReady(t *testing.T) {
	const sandbox = "registry.k8s.io/pause:3.9"

	// 自定义 config_path 生效的正例：certs.d 根取自 config.toml。
	t.Run("honor the custom root when config_path points to one", func(t *testing.T) {
		node := newFakeNode(t)
		node.write("/opt/containerd/certs.d/registry.k8s.io/hosts.toml", "server = \"https://mirror.example.com\"\n")
		if !registryMirrorReady(node.env(), EnvFacts{ContainerdConfigPath: "/opt/containerd/certs.d", ContainerdSandbox: sandbox}, "") {
			t.Fatal("hosts.toml under the custom config_path is present; should be ready")
		}
	})

	// 反例：默认根下放着 hosts.toml，但 config_path 指的是别处——必须判不就绪，
	// 否则"写死了 /etc/containerd/certs.d"这个旧毛病就会悄悄回来。
	t.Run("do not fall back to the default root when config_path is non-empty", func(t *testing.T) {
		node := newFakeNode(t)
		node.write("/etc/containerd/certs.d/registry.k8s.io/hosts.toml", "server = \"https://mirror.example.com\"\n")
		if registryMirrorReady(node.env(), EnvFacts{ContainerdConfigPath: "/opt/containerd/certs.d", ContainerdSandbox: sandbox}, "") {
			t.Fatal("when config_path points to /opt/containerd/certs.d, the default root should not be checked")
		}
	})

	t.Run("not ready if any referenced prefix lacks hosts.toml", func(t *testing.T) {
		node := newFakeNode(t)
		node.write("/etc/containerd/certs.d/registry.k8s.io/hosts.toml", "server = \"https://mirror.example.com\"\n")
		facts := EnvFacts{ContainerdConfigPath: "/etc/containerd/certs.d", ContainerdSandbox: sandbox}
		if registryMirrorReady(node.env(), facts, "nvcr.io/foo/pause:1") {
			t.Fatal("proxy image is on nvcr.io but has no hosts.toml under it; should be not ready")
		}
		// 补上第二个前缀后同样一份输入就该就绪：证明上一条失败的原因正是"缺了那个前缀"。
		node.write("/etc/containerd/certs.d/nvcr.io/hosts.toml", "server = \"https://mirror.example.com\"\n")
		if !registryMirrorReady(node.env(), facts, "nvcr.io/foo/pause:1") {
			t.Fatal("ready when both referenced prefixes are present")
		}
	})

	t.Run("fall back to containerd default /etc/containerd/certs.d when config_path is empty", func(t *testing.T) {
		node := newFakeNode(t)
		node.write("/etc/containerd/certs.d/docker.io/hosts.toml", "server = \"https://mirror.example.com\"\n")
		// 裸名与"首段没有 . 或 :"的私有前缀都算 docker.io：两个镜像只该产生一个待检查前缀。
		facts := EnvFacts{ContainerdSandbox: "pause:3.9"}
		if !registryMirrorReady(node.env(), facts, "myregistry/pause") {
			t.Fatal("with empty config_path, look for docker.io/hosts.toml under the default root")
		}
	})

	t.Run("not ready when no referenced image can be read", func(t *testing.T) {
		node := newFakeNode(t)
		node.write("/etc/containerd/certs.d/docker.io/hosts.toml", "server = \"https://mirror.example.com\"\n")
		if registryMirrorReady(node.env(), EnvFacts{}, "") {
			t.Fatal("without any referenced image readiness cannot be proven; must be false")
		}
	})
}

func TestCollectFactsRejectsUnresolvedTildeToolsDir(t *testing.T) {
	node := newFakeNode(t)

	_, err := CollectFacts(context.Background(), node.env(), Options{Host: "10.0.0.3", ToolsDir: "~/.nodeferry/tools"})
	if err == nil {
		t.Fatal("ToolsDir with an unexpanded ~ must error (otherwise staging usage silently becomes 0 and the anomaly is hidden)")
	}
	if !strings.Contains(err.Error(), "~") {
		t.Fatalf("error should name the unexpanded ~: %v", err)
	}
}

func TestCollectFactsReportsLeftoverJoinSpec(t *testing.T) {
	// 窗口凭据（<ToolsDir>/join-spec.json）在不在，是一条**判据**：它在的时候决策拍必须保留
	// join 收尾，否则那份明文 token 永远留在节点上（真机 2026-11-14 的缺陷）。
	node := newFakeNode(t)
	node.cmd("hostname", "exec-01\n", nil)
	tools := "/opt/nodeferry/tools"

	facts, err := CollectFacts(context.Background(), node.env(), Options{Host: "10.0.0.3", ToolsDir: tools})
	if err != nil {
		t.Fatalf("collection failed: %v", err)
	}
	if facts.JoinSpecPresent {
		t.Fatal("must be false without join-spec.json")
	}

	node.write(tools+"/"+JoinSpecFileName, `{"URL":"192.0.2.10:6443","Token":"aaa.bbb"}`)
	facts, err = CollectFacts(context.Background(), node.env(), Options{Host: "10.0.0.3", ToolsDir: tools})
	if err != nil {
		t.Fatalf("collection failed: %v", err)
	}
	if !facts.JoinSpecPresent {
		t.Fatal("must be true when join-spec.json exists")
	}
}

func TestCollectFactsRejectsInvalidCACert(t *testing.T) {
	node := newFakeNode(t)
	node.cmd("hostname", "bad-ca\n", nil)
	// "文件在、内容不是合法 PEM"是真异常（区别于"文件不在"，那是正常状态）。
	node.write("/etc/kubernetes/ssl/ca.crt", "this is not PEM, just plain text\n")

	_, err := CollectFacts(context.Background(), node.env(), Options{Host: "10.0.0.7", ToolsDir: "/opt/nodeferry/tools"})
	if err == nil {
		t.Fatal("must error when ca.crt exists but is not valid PEM")
	}
	if !strings.Contains(err.Error(), "10.0.0.7") {
		t.Fatalf("error should include Host to locate the node: %v", err)
	}
}

func TestCollectEnvFactsSandboxPrefixCoversBothContainerdForms(t *testing.T) {
	// containerd 1.x 写 `sandbox_image`、2.x 写 `sandbox`，而 configValue 是按**前缀**匹配的：
	// 一个 `sandbox` 键要同时覆盖两代写法。这里读不到就会让 referencedRegistries 少一个前缀，
	// 镜像加速判据随之变成假阴性（去查一个不存在的目录、整批硬失败）或假阳性（放行后卡在不可逆窗口）。
	tests := []struct {
		name   string
		config string
		want   string
	}{
		{
			name:   "containerd 1.x sandbox_image",
			config: "[plugins.\"io.containerd.grpc.v1.cri\"]\n  sandbox_image = \"registry.k8s.io/pause:3.6\"\n",
			want:   "registry.k8s.io/pause:3.6",
		},
		{
			name:   "containerd 2.x sandbox",
			config: "[plugins.\"io.containerd.grpc.v1.cri\"]\n  sandbox = \"registry.k8s.io/pause:3.9\"\n",
			want:   "registry.k8s.io/pause:3.9",
		},
		{
			name:   "empty string when the config has no such entry",
			config: "version = 2\n",
			want:   "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			node := newFakeNode(t)
			node.write("/etc/containerd/config.toml", tc.config)
			facts := collectEnvFacts(context.Background(), node.env(), "gpu-1", "")
			if facts.ContainerdSandbox != tc.want {
				t.Fatalf("ContainerdSandbox = %q, want %q", facts.ContainerdSandbox, tc.want)
			}
			if tc.want == "" {
				return
			}
			// 顺带钉住"读到的 sandbox 真的参与镜像加速判据"：certs.d 下补上它那个前缀就该就绪。
			prefix := registryPrefix(tc.want)
			node.write("/etc/containerd/certs.d/"+prefix+"/hosts.toml", "server = \"https://mirror.example.com\"\n")
			if facts = collectEnvFacts(context.Background(), node.env(), "gpu-1", ""); !facts.RegistryMirror {
				t.Fatalf("certs.d already has %s/hosts.toml; RegistryMirror should be true", prefix)
			}
		})
	}
}

// TestProxyImageFromManifestAcceptsListForm 锁住一处会连累镜像加速判据的解析坑：
// YAML 列表写法（`- image: <ref>`）下，取"行内第 2 个字段"会得到 `image:` 这个垃圾值，
// 它不是镜像名，却会被当成镜像名去算 registry 前缀。
func TestProxyImageFromManifestAcceptsListForm(t *testing.T) {
	const manifest = `apiVersion: v1
kind: Pod
spec:
  containers:
  - image: nexus.internal:5000/proxy/nginx:1.30.1-alpine
    name: proxy
    imagePullPolicy: IfNotPresent
`
	node := newFakeNode(t)
	node.write(proxyManifestPath, manifest)

	if got := proxyImageFromManifest(node.env()); got != "nexus.internal:5000/proxy/nginx:1.30.1-alpine" {
		t.Fatalf("proxy image in list form should take the value after image:, got %q", got)
	}
}
