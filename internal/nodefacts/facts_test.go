package nodefacts

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

// selfSignedCA 生成一张自签 CA 证书（PEM），用于固定算法关系。
func selfSignedCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kubernetes"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestParseKVTabSeparated(t *testing.T) {
	out := "hostname\tn1\nkubelet_state\tactive\nkubelet_version\tv1.36.4\nca_b64\tAA=="
	kv, err := parseKV(out)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if kv["hostname"] != "n1" || kv["kubelet_state"] != "active" || kv["ca_b64"] != "AA==" {
		t.Fatalf("字段解析错误: %#v", kv)
	}
}

func TestParseKVMissingKeyIsError(t *testing.T) {
	// 关键字段缺失必须报错：bash 版正是"变量为空 → 比较通过"造成假绿灯。
	if _, err := parseKV("hostname\tn1\n"); err == nil {
		t.Fatal("缺少 kubelet_state 应当报错")
	}
}

func TestParseKVKeepsEqualSignInValue(t *testing.T) {
	kv, err := parseKV("kubelet_state\tactive\nunparsed_noise\nca_b64\tab=cd==")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if kv["ca_b64"] != "ab=cd==" {
		t.Fatalf("base64 里的 = 被截断: %q", kv["ca_b64"])
	}
	if !strings.Contains(kv["__unparsed"], "unparsed_noise") {
		t.Fatalf("无法解析的行应被记录，实际: %#v", kv)
	}
}

// TestParseEnvFacts 固定环境类事实的解析：这些值直接进入前提条件门禁，
// 解析错一个字段就会错误放行。
func TestParseEnvFacts(t *testing.T) {
	kv := map[string]string{
		"cgroup_version":               "cgroup2fs",
		"kernel_release":               "5.15.0-119-generic",
		"swap_on":                      "0",
		"nft_ok":                       "1",
		"host_resolvable":              "1",
		"sysctl":                       "net.ipv4.ip_forward=1;vm.overcommit_memory=1;",
		"containerd_active":            "active",
		"containerd_enabled":           "enabled",
		"containerd_systemd_cgroup":    "1",
		"runc_ok":                      "1",
		"containerd_config_path":       "/etc/containerd/certs.d",
		"containerd_sandbox":           "registry.k8s.io/pause:3.10",
		"containerd_runc":              "/usr/local/bin/runc",
		"registry_mirror":              "1",
		"cni_bins":                     "cilium-cni,portmap,host-local,loopback,bridge,",
		"cni_conf_dir":                 "1",
		"proxy_manifest":               "1",
		"proxy_image":                  "mirror.example.com/docker.io/library/nginx:1.30.1-alpine",
		"proxy_image_local":            "1",
		"kubeadm_version":              "v1.34.1",
		"kubelet_unit_bin":             "/usr/local/bin/kubelet",
		"kubelet_env":                  "1",
		"kubelet_config":               "1",
		"kubelet_client_ca":            "/etc/kubernetes/ssl/ca.crt",
		"kubelet_cgroup_driver":        "systemd",
		"kubelet_protect_kernel":       "1",
		"kubelet_server_tls_bootstrap": "0",
		"pki_layout":                   "/etc/kubernetes/ssl",
	}
	e := parseEnvFacts(kv)
	if e.ProxyImageLocal != "1" {
		t.Fatalf("代理镜像本地存在性解析错误: %q", e.ProxyImageLocal)
	}
	if e.CgroupVersion != "cgroup2fs" || e.SwapOn != 0 || !e.NftOK || !e.HostResolvable {
		t.Fatalf("主机类字段解析错误: %#v", e)
	}
	if e.Sysctl["net.ipv4.ip_forward"] != "1" || e.Sysctl["vm.overcommit_memory"] != "1" {
		t.Fatalf("sysctl 解析错误: %#v", e.Sysctl)
	}
	if len(e.CNIBins) != 5 || e.CNIBins[0] != "cilium-cni" {
		t.Fatalf("CNI 插件解析错误: %#v", e.CNIBins)
	}
	if !e.ContainerdActive || !e.ContainerdEnabled || !e.ContainerdSystemdCgroup || !e.RegistryMirror || !e.RuncOK {
		t.Fatalf("容器运行时字段解析错误: %#v", e)
	}
	if e.KubeletClientCAFile != "/etc/kubernetes/ssl/ca.crt" || e.KubeletCgroupDriver != "systemd" {
		t.Fatalf("kubelet 配置解析错误: %#v", e)
	}
	if !e.ProtectKernelDefaults || e.ServerTLSBootstrap {
		t.Fatalf("kubelet 布尔项解析错误: %#v", e)
	}
	if e.PkiLayout != "/etc/kubernetes/ssl" {
		t.Fatalf("pki 布局解析错误: %q", e.PkiLayout)
	}
}

// TestSwapUnknownIsNotZero：swapon 不存在时不能把"读不到"当成"swap 已关闭"。
func TestSwapUnknownIsNotZero(t *testing.T) {
	if got := parseEnvFacts(map[string]string{"swap_on": "unknown"}).SwapOn; got != -1 {
		t.Fatalf("未知取值应为 -1，实际 %d", got)
	}
	if got := parseEnvFacts(map[string]string{}).SwapOn; got != -1 {
		t.Fatalf("缺失取值应为 -1，实际 %d", got)
	}
	if got := parseEnvFacts(map[string]string{"swap_on": "2"}).SwapOn; got != 2 {
		t.Fatalf("正常取值应为 2，实际 %d", got)
	}
}

func TestParsePairs(t *testing.T) {
	got := parsePairs("a=1;b=2;")
	if got["a"] != "1" || got["b"] != "2" {
		t.Fatalf("parsePairs = %#v", got)
	}
	if got := parsePairs("d=x=y;"); got["d"] != "x=y" {
		t.Fatalf("值里的 = 应保留: %#v", got)
	}
	if len(parsePairs("")) != 0 {
		t.Fatal("空串应得到空表")
	}
}

// TestCollectScriptIsReadOnly 守住采集脚本的"只读"不变量：
// 它会在生产节点上执行，任何写入/重启动作都不该出现在这里。
func TestCollectScriptIsReadOnly(t *testing.T) {
	forbidden := []string{"rm ", "mv ", "sed -i", "chmod ", "chown ", "tee ", "systemctl stop",
		"systemctl start", "systemctl restart", "systemctl enable", "systemctl disable", "kubeadm reset", "> /etc"}
	for _, f := range forbidden {
		if strings.Contains(collectScript, f) {
			t.Errorf("采集脚本不应包含写操作 %q", f)
		}
	}
	// 门禁判据必须真的被采集，否则上层只能靠默认值判断（假绿灯）。
	for _, key := range []string{"cgroup_version", "kernel_release", "swap_on", "sysctl", "containerd_active",
		"containerd_systemd_cgroup", "runc_ok", "registry_mirror", "cni_bins", "proxy_manifest", "kubelet_config",
		"gpu_devices", "gpu_smi", "gpu_driver", "device_plugins", "cdi_dirs",
		"kubelet_client_ca", "kubelet_protect_kernel", "kubelet_server_tls_bootstrap", "pki_layout"} {
		if !strings.Contains(collectScript, "kv "+key+" ") {
			t.Errorf("采集脚本缺少字段 %q", key)
		}
	}
}

func TestSplitCSV(t *testing.T) {
	got := splitCSV("192.0.2.21,192.0.2.22,")
	if len(got) != 2 || got[0] != "192.0.2.21" {
		t.Fatalf("splitCSV = %#v", got)
	}
	if splitCSV("") != nil {
		t.Fatal("空串应返回 nil")
	}
}

func TestKubeadmJoinTokenHashEqualsPubkeyFingerprint(t *testing.T) {
	// 用自签证书固定算法关系：kubeadm 的 join hash == 公钥 SPKI 的 sha256 == 集群 CA 指纹；
	// 与"证书整体 DER 的 sha256"不同（早期实现正是后者，被门禁拦下）。
	pemBytes := selfSignedCA(t)
	fp, err := FingerprintFromCertPEM(pemBytes)
	if err != nil {
		t.Fatalf("指纹计算失败: %v", err)
	}
	hash, err := KubeadmJoinTokenHashFromPEM(pemBytes)
	if err != nil {
		t.Fatalf("join hash 计算失败: %v", err)
	}
	if hash != "sha256:"+fp {
		t.Fatalf("join hash(%s) 必须等于 sha256:+公钥指纹(%s)", hash, fp)
	}
	cert, err := parseCert(pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	derSum := sha256.Sum256(cert.Raw)
	if hash == "sha256:"+hex.EncodeToString(derSum[:]) {
		t.Fatal("join hash 不应该是证书 DER 的 sha256")
	}
}

// TestParseGPUFacts 固定 GPU 事实的解析：nvidia-smi 是否存在是
// “目标集群 operator 会不会重装宿主驱动”的分水岭，不能解析错。
func TestParseGPUFacts(t *testing.T) {
	g := parseGPUFacts(map[string]string{
		"gpu_devices":         "2",
		"gpu_pci":             "2",
		"gpu_smi":             "/usr/bin/nvidia-smi",
		"gpu_driver":          "550.90.07",
		"gpu_mig":             "1",
		"gpu_driver_state":    "0",
		"gpu_refcnt":          "3",
		"device_plugins":      "nvidia-gpu.sock,",
		"nvidia_dropin":       "1",
		"nvidia_runtime_toml": "1",
		"cdi_dirs":            "/etc/cdi,/var/run/cdi,",
	})
	if g.Devices != 2 || g.PCIDevices != 2 || g.MIGInstances != 1 {
		t.Fatalf("计数解析错误: %#v", g)
	}
	if g.NvidiaSMI != "/usr/bin/nvidia-smi" || g.DriverVersion != "550.90.07" {
		t.Fatalf("驱动字段解析错误: %#v", g)
	}
	if g.DriverState || g.DriverRefcnt != "3" {
		t.Fatalf("驱动状态解析错误: %#v", g)
	}
	if len(g.DeviceSockets) != 1 || g.DeviceSockets[0] != "nvidia-gpu.sock" {
		t.Fatalf("device plugin socket 解析错误: %#v", g.DeviceSockets)
	}
	if !g.NvidiaDropin || !g.NvidiaRuntimeTOML || len(g.CDIDirs) != 2 {
		t.Fatalf("运行时残留解析错误: %#v", g)
	}
}

// TestParseGPUFactsOnPlainNode：普通节点上这些取值全部缺失，不能解析成“有 GPU”。
func TestParseGPUFactsOnPlainNode(t *testing.T) {
	g := parseGPUFacts(map[string]string{})
	if g.Devices != -1 || g.PCIDevices != -1 {
		t.Fatalf("缺失应记为未知(-1)，而不是 0：%#v", g)
	}
	if g.NvidiaSMI != "" || len(g.DeviceSockets) != 0 {
		t.Fatalf("普通节点不应有 GPU 痕迹: %#v", g)
	}
}

// TestCollectScriptForEmbedsStagingPath：staging 占用要量的是**配置的工作目录**，
// 不是写死的 /root/tools——否则换了默认值以后报告里永远是 0，还看不出异常。
func TestCollectScriptForEmbedsStagingPath(t *testing.T) {
	script := collectScriptFor("/root/.nodeferry/tools")
	if strings.Contains(script, toolsStagingPlaceholder) {
		t.Fatalf("占位符没有被替换：%s", script)
	}
	// ShellQuote 只在必要时加引号：安全路径保持裸写（可读性更好），所以这里比对裸写形式。
	if !strings.Contains(script, `du -sm /root/.nodeferry/tools/staging`) {
		t.Errorf("staging 路径应嵌进 du：%s", script)
	}
	// 模板本身必须保持可执行形状（其余字段都在），替换只动了一处。
	if strings.Count(script, "kv ") != strings.Count(collectScript, "kv ") {
		t.Errorf("替换不应增删采集字段")
	}
}

// TestCollectScriptForQuotesPaths：toolsDir 来自配置，可能带空格/引号；拼进 shell 必须被引号包住。
func TestCollectScriptForQuotesPaths(t *testing.T) {
	script := collectScriptFor("/srv/my tools")
	if !strings.Contains(script, `'/srv/my tools/staging'`) {
		t.Errorf("带空格的 staging 路径必须被引号包住：%s", script)
	}
	if strings.Contains(script, "du -sm /srv/my tools/staging") {
		t.Errorf("未加引号的路径会被 shell 拆词：%s", script)
	}
}

// TestValidateToolsDirRejectsUnresolvedTilde：未展开的 `~` 会让 du 静默量不到目录
// （staging_mb=0，报告里看不出问题），必须在入口拒掉。
func TestValidateToolsDirRejectsUnresolvedTilde(t *testing.T) {
	for _, bad := range []string{"~", "~/.nodeferry/tools"} {
		if err := validateToolsDir(bad); err == nil {
			t.Errorf("validateToolsDir(%q) 应当报错", bad)
		}
	}
	for _, good := range []string{"/root/.nodeferry/tools", "/srv/nodeferry", ""} {
		if err := validateToolsDir(good); err != nil {
			t.Errorf("validateToolsDir(%q) 不应报错: %v", good, err)
		}
	}
}
