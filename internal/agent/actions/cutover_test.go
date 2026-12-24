package actions

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/nodeio"
)

// 本文件是 cutover 的验收：**方向性幂等**（契约 §2.3）、门禁零改动、保留清单、备份、
// 渲染与 checksum、窗口内凭据、工具缺失时的降级。
//
// 测试姿势与 joinspec_test.go / actions_test.go 一致：真实临时文件系统 + 命令表（newFakeNode），
// 断言全部写死——不调用实现里的同一个函数去"自证"（checksum 就是典型：这里独立算一遍 sha256）。

const (
	cutoverTestToolsDir   = "/var/lib/nodeferry/tools"
	cutoverTestOldCP      = "192.0.2.99"
	cutoverTestTargetHost = "192.0.2.21"
	cutoverTestTargetAPI  = "https://192.0.2.21:6443"
	cutoverTestProxyImage = "registry.k8s.io/nginx:1.25"
)

// cutoverTestOldNginxConf 是"代理还指着源集群"的现场文件。只保留 nginxUpstreams 认得的那一行
// 之外的骨架没有必要，这里刻意写小，让"旧地址还在不在"这个断言一眼可读。
const cutoverTestOldNginxConf = `error_log stderr notice;
stream {
  upstream kube_apiserver {
    least_conn;
    server 192.0.2.99:6443;
    }
}
`

const cutoverTestOldProxyManifest = `apiVersion: v1
kind: Pod
metadata:
  name: nginx-proxy
  namespace: kube-system
  annotations:
    nginx-cfg-checksum: "oldchecksum"
spec:
  hostNetwork: true
  containers:
  - name: nginx-proxy
    image: registry.k8s.io/nginx:1.25
`

const cutoverTestContainerdToml = `version = 2

[plugins."io.containerd.grpc.v1.cri"]
  sandbox_image = "registry.k8s.io/pause:3.9"
  [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
    runtime_type = "io.containerd.runc.v2"
    BinaryName = "/usr/bin/runc"
    SystemdCgroup = true
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
`

// cutoverTestDeps 是 cutover 测试的标准 Deps（Host 只进报告，ToolsDir 决定备份与凭据落点）。
func cutoverTestDeps(n *fakeNode) Deps {
	env, _ := n.cutoverNodeEnv()
	return Deps{Node: env, Host: "192.0.2.31", ToolsDir: cutoverTestToolsDir}
}

// cutoverNodeEnv 复刻 fakeNode.node() 的注入，并补两件 fakeNode 本身不做的事：
//
//	① 把每条命令记下来——cutover 的"清场"大半只能从"跑了哪条命令"上验证
//	（nft 表删没删在文件系统上看不出来）；
//	② `systemctl stop kubelet` 之后 is-active 返回 inactive。fakeNode 的命令表是**节点状态**
//	而不是命令日志，无状态地一直回 active 的假节点会让"kubelet 未运行"这条判据永远不成立。
func (n *fakeNode) cutoverNodeEnv() (*nodeio.Env, *[]string) {
	calls := &[]string{}
	env := &nodeio.Env{Env: &nodefacts.Env{
		Root: n.root,
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			line := strings.TrimSpace(name + " " + strings.Join(args, " "))
			*calls = append(*calls, line)
			out, ok := n.cmds[line]
			if !ok {
				return "", &execNotFound{name: name}
			}
			if line == "systemctl stop kubelet" {
				n.cmds["systemctl is-active kubelet"] = "inactive\n"
			}
			return out, nil
		},
		LookPath: func(name string) (string, error) {
			if p, ok := n.paths[name]; ok {
				return p, nil
			}
			return "", &execNotFound{name: name}
		},
	}}
	// 两个跑命令的接缝指向同一份假命令表（见 actions_test.go 的同款说明）。
	env.CaptureRun = env.Run
	return env, calls
}

// cutoverTestCertPEM 造一张自签 CA：ca.crt 与 kubelet 客户端证书都必须是合法 PEM，
// 否则 facts 采集会（正确地）报错，测试就变成在验别的东西了。
func cutoverTestCertPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate test key failed: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kubernetes"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("sign test certificate failed: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// cutoverGatedNode 造一棵**能通过本地门禁**的节点树：kubespray 形态、kubelet 在跑、旧身份齐全、
// 代理指着源集群 cutoverTestOldCP。每个文件的形态都由 gate 的判据决定（见 internal/gate）。
//
// 返回的 fakeNode 就是"这台假节点"：命令表 = 节点状态，写文件 = 节点上的文件。
func cutoverGatedNode(t *testing.T) *fakeNode {
	t.Helper()
	n := newFakeNode(t)
	certPEM := cutoverTestCertPEM(t)

	// —— A 主机与内核 ——
	n.cmd("hostname", "gpu-a1\n")
	n.cmd("stat -fc %T /sys/fs/cgroup", "cgroup2fs\n")
	n.cmd("uname -r", "5.15.0-119-generic\n")
	n.hasPath("swapon", "/sbin/swapon")
	n.cmd("swapon --show=NAME --noheadings", "")
	n.cmd("getent hosts gpu-a1", "192.0.2.31 gpu-a1\n")
	for k, v := range map[string]string{
		"net.ipv4.ip_forward":                 "1",
		"net.bridge.bridge-nf-call-iptables":  "1",
		"net.bridge.bridge-nf-call-arptables": "1",
		"net.bridge.bridge-nf-call-ip6tables": "1",
		"kernel.keys.root_maxbytes":           "25000000",
		"kernel.keys.root_maxkeys":            "1000000",
		"kernel.panic":                        "10",
		"kernel.panic_on_oops":                "1",
		"vm.overcommit_memory":                "1",
		"vm.panic_on_oom":                     "0",
	} {
		n.cmd("sysctl -n "+k, v+"\n")
	}

	// —— B 容器运行时 ——
	n.cmd("systemctl is-active containerd", "active\n")
	n.cmd("systemctl is-enabled containerd", "enabled\n")
	n.write("/etc/containerd/config.toml", cutoverTestContainerdToml)
	n.write("/etc/containerd/certs.d/registry.k8s.io/hosts.toml", "server = \"https://mirror.invalid\"\n")
	if err := n.node().WriteFile("/usr/bin/runc", []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatalf("create runc failed: %v", err)
	}

	// —— C CNI 与本地代理 ——
	for _, name := range []string{"cilium-cni", "portmap", "host-local", "loopback", "bridge"} {
		n.write(filepath.Join("/opt/cni/bin", name), "bin\n")
	}
	n.write("/etc/cni/net.d/10-cilium.conf", "old cni conf\n")
	n.write("/etc/nginx/nginx.conf", cutoverTestOldNginxConf)
	n.write("/etc/kubernetes/manifests/nginx-proxy.yml", cutoverTestOldProxyManifest)

	// —— D kubelet 配置与身份 ——
	n.write("/etc/kubernetes/kubelet-config.yaml", "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\ncgroupDriver: systemd\n")
	n.write("/etc/kubernetes/kubelet.env", "KUBELET_HOSTNAME=gpu-a1\n")
	n.cmd("systemctl is-active kubelet", "active\n")
	n.cmd("systemctl stop kubelet", "")
	n.write("/etc/kubernetes/kubelet.conf", "apiVersion: v1\nkind: Config\nserver: https://localhost:6443\n")
	n.write("/etc/kubernetes/bootstrap-kubelet.conf", "bootstrap\n")
	n.write("/etc/kubernetes/ssl/ca.crt", string(certPEM))
	n.write("/var/lib/kubelet/pki/kubelet-client-current.pem", string(certPEM))
	n.write("/var/lib/kubelet/config.yaml", "old kubelet config\n")
	n.write("/var/lib/kubelet/kubeadm-flags.env", "KUBELET_KUBEADM_ARGS=--x\n")
	n.write("/var/lib/kubelet/plugins_registry/nfs.csi.k8s.io-reg.sock", "dead socket\n")
	n.write("/var/lib/kubelet/plugins/nfs.csi.k8s.io/csi.sock", "dead driver\n")

	// —— 只读事实命令（不进门禁，但让报告里的字段不是空的）——
	n.cmd("df -Pm /", "Filesystem 1M-blocks Used Available Capacity Mounted on\n/dev/sda1 200000 100000 96000 52% /\n")
	n.cmd("du -sm "+cutoverTestToolsDir+"/staging", "1234\t"+cutoverTestToolsDir+"/staging\n")

	// —— 清理类命令：工具存在，且当下确有旧集群残留 ——
	n.hasPath("ip", "/usr/sbin/ip")
	n.cmd("ip -o link", strings.Join([]string{
		"1: lo: <LOOPBACK,UP,LOWER_UP> mtu 65536 qdisc noqueue state UNKNOWN mode DEFAULT group default qlen 1000",
		"2: eth0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc fq_codel state UP mode DEFAULT group default qlen 1000",
		"7: cilium_host@cilium_net: <BROADCAST,MULTICAST,NOARP,UP,LOWER_UP> mtu 1500 qdisc noqueue state UP mode DEFAULT group default qlen 1000",
		"8: cilium_net@cilium_host: <BROADCAST,MULTICAST,NOARP,UP,LOWER_UP> mtu 1500 qdisc noqueue state UP mode DEFAULT group default qlen 1000",
		"9: lxc1234@if6: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc noqueue state UP mode DEFAULT group default qlen 1000",
	}, "\n")+"\n")
	n.cmd("ip link del cilium_host", "")
	n.cmd("ip link del cilium_net", "")
	n.cmd("ip link del lxc1234", "")

	n.hasPath("nft", "/usr/sbin/nft")
	n.cmd("nft list tables", "table ip filter\ntable inet cilium\ntable ip kube-proxy\n")
	n.cmd("nft delete table inet cilium", "")
	n.cmd("nft delete table ip kube-proxy", "")

	n.hasPath("crictl", "/usr/bin/crictl")
	n.cmd("crictl -r unix:///run/containerd/containerd.sock inspecti "+cutoverTestProxyImage, "")
	n.cmd("crictl --runtime-endpoint unix:///run/containerd/containerd.sock ps -aq", "c1\nc2\n")
	n.cmd("crictl --runtime-endpoint unix:///run/containerd/containerd.sock rm -f c1 c2", "")
	n.cmd("crictl --runtime-endpoint unix:///run/containerd/containerd.sock pods -q", "p1\n")
	n.cmd("crictl --runtime-endpoint unix:///run/containerd/containerd.sock rmp -f p1", "")
	return n
}

// cutoverJoinSpec 是随 cutover 下发的窗口内凭据。
func cutoverJoinSpec() contract.JoinSpec {
	return contract.JoinSpec{
		URL:            "192.0.2.21:6443",
		Token:          "abcdef.0123456789abcdef",
		CACertHash:     "sha256:2222222222222222222222222222222222222222222222222222222222222222",
		ServerOverride: "localhost:6443",
	}
}

func cutoverArgs(join *contract.JoinSpec) contract.CutoverArgs {
	return contract.CutoverArgs{
		To:    contract.TargetRef{Name: "target", APIServer: cutoverTestTargetAPI, CAFingerprint: "sha256:beef"},
		OldCP: cutoverTestOldCP,
		Join:  join,
	}
}

// readNodeFile 直接读宿主机上的假节点文件（不经 nodeio），用来做"逐字节一致"的断言。
func readNodeFile(t *testing.T, n *fakeNode, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(n.root, path))
	if err != nil {
		t.Fatalf("read %s failed: %v", path, err)
	}
	return data
}

// ---- 1. 门禁不过：一个文件都不许改 ----------------------------------------------------------

// TestCutoverGateFailureChangesNothing 是"不可逆窗口"最前面那道闸：
// 门禁不过就必须立刻返回，且现场逐字节不变（连备份都不该建）。
func TestCutoverGateFailureChangesNothing(t *testing.T) {
	// 一棵"裸机"事实树：没有 containerd 配置、没有 CNI、没有 nft、kubelet 没跑……
	n := newFakeNode(t)
	n.write("/etc/nginx/nginx.conf", "listen 127.0.0.1:6443;\n")
	n.write("/etc/kubernetes/kubelet.conf", "server: https://localhost:6443\n")
	n.write("/etc/kubernetes/manifests/nginx-proxy.yml", "image: registry.k8s.io/nginx:1.25\n")

	beforeConf := readNodeFile(t, n, "/etc/nginx/nginx.conf")
	beforeKubeletConf := readNodeFile(t, n, "/etc/kubernetes/kubelet.conf")

	res, err := Cutover(context.Background(), cutoverTestDeps(n), cutoverArgs(nil))
	if err == nil {
		t.Fatal("must return an error when the gate fails")
	}
	if !strings.Contains(err.Error(), "local gate did not pass") || !strings.Contains(err.Error(), "no files changed") {
		t.Fatalf("error must state that the gate blocked it and no files were changed, got: %v", err)
	}
	if res != (contract.CutoverResult{}) {
		t.Fatalf("result must be zero value when the gate fails, got: %+v", res)
	}
	if got := readNodeFile(t, n, "/etc/nginx/nginx.conf"); string(got) != string(beforeConf) {
		t.Fatalf("nginx.conf was changed although the gate failed:\n got=%q\nwant=%q", got, beforeConf)
	}
	if got := readNodeFile(t, n, "/etc/kubernetes/kubelet.conf"); string(got) != string(beforeKubeletConf) {
		t.Fatalf("kubelet.conf was changed although the gate failed:\n got=%q\nwant=%q", got, beforeKubeletConf)
	}
	if n.node().DirExists(cutoverTestToolsDir + "/backup") {
		t.Fatal("backup directory must not be created when the gate fails")
	}
	if n.node().FileExists(filepath.Join(cutoverTestToolsDir, joinSpecFile)) {
		t.Fatal("join credential must not be written when the gate fails")
	}
}

// ---- 2. 完整流程：清场 + purge + 改指 + 凭据 + 复核 --------------------------------

func TestCutoverFullFlow(t *testing.T) {
	n := cutoverGatedNode(t)
	env, calls := n.cutoverNodeEnv()
	deps := Deps{Node: env, Host: "192.0.2.31", ToolsDir: cutoverTestToolsDir}
	join := cutoverJoinSpec()

	res, err := Cutover(context.Background(), deps, cutoverArgs(&join))
	if err != nil {
		t.Fatalf("cutover should not fail on a passing tree: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("final state should be old identity removed + proxy repointed, got: %+v", res)
	}

	// —— 清场：命令层面钉死"确实动手了，且用的是固定 endpoint" ——
	mustCall := func(line string) {
		t.Helper()
		for _, c := range *calls {
			if c == line {
				return
			}
		}
		t.Fatalf("did not run %q; commands run:\n  %s", line, strings.Join(*calls, "\n  "))
	}
	mustCall("systemctl stop kubelet")
	mustCall("crictl --runtime-endpoint unix:///run/containerd/containerd.sock rm -f c1 c2")
	mustCall("crictl --runtime-endpoint unix:///run/containerd/containerd.sock rmp -f p1")
	mustCall("nft delete table inet cilium")
	mustCall("nft delete table ip kube-proxy")
	mustCall("ip link del cilium_host")
	mustCall("ip link del lxc1234")

	// —— 清场：文件系统层面 ——
	for _, gone := range []string{
		"/etc/cni/net.d/10-cilium.conf",
		"/var/lib/kubelet/plugins_registry/nfs.csi.k8s.io-reg.sock",
		"/var/lib/kubelet/plugins/nfs.csi.k8s.io/csi.sock",
	} {
		if env.FileExists(gone) {
			t.Fatalf("%s should be deleted after cleanup", gone)
		}
	}
	if !env.DirExists("/etc/cni/net.d") {
		t.Fatal("only the contents of /etc/cni/net.d should be cleared; the directory itself must be kept (the next gate round needs it)")
	}

	// —— purge：删旧身份，保留 kubespray 侧与代理文件 ——
	for _, gone := range []string{
		cutoverKubeletConfPath,
		cutoverBootstrapConfPath,
		cutoverCACertPath,
		filepath.Join(cutoverKubeletPkiDir, "kubelet-client-current.pem"),
		filepath.Join(cutoverKubeletDir, "config.yaml"),
		filepath.Join(cutoverKubeletDir, "kubeadm-flags.env"),
	} {
		if env.FileExists(gone) {
			t.Fatalf("%s should be deleted after purge", gone)
		}
	}
	for _, kept := range []string{
		cutoverKubeletEnvPath,
		cutoverKubeletConfigPath,
		cutoverNginxConfPath,
		cutoverProxyManifestPath,
		"/etc/containerd/config.toml",
	} {
		if !env.FileExists(kept) {
			t.Fatalf("purge must keep %s", kept)
		}
	}

	// —— 改指：渲染 + 备份 + checksum ——
	conf := string(readNodeFile(t, n, cutoverNginxConfPath))
	if !strings.Contains(conf, "    server "+cutoverTestTargetHost+":6443;\n") {
		t.Fatalf("nginx.conf upstream should point to target %s, got:\n%s", cutoverTestTargetHost, conf)
	}
	if strings.Contains(conf, cutoverTestOldCP) {
		t.Fatalf("nginx.conf must no longer contain the old control-plane address %s:\n%s", cutoverTestOldCP, conf)
	}
	if !strings.Contains(conf, "listen        127.0.0.1:6443;") {
		t.Fatalf("template must be rendered verbatim (listen line is missing):\n%s", conf)
	}

	// checksum 独立算一遍：不调实现里的任何函数。
	sum := sha256.Sum256([]byte(conf))
	manifest := string(readNodeFile(t, n, cutoverProxyManifestPath))
	if !strings.Contains(manifest, `nginx-cfg-checksum: "`+hex.EncodeToString(sum[:])+`"`) {
		t.Fatalf("checksum in the manifest must equal sha256 of the actual nginx.conf (%s), manifest:\n%s",
			hex.EncodeToString(sum[:]), manifest)
	}
	if !strings.Contains(manifest, "image: "+cutoverTestProxyImage) {
		t.Fatalf("manifest image should come from node facts (%s), got:\n%s", cutoverTestProxyImage, manifest)
	}

	// 备份：旧文件副本，内容与被覆盖前逐字节一致。
	entries := env.ListDir(cutoverTestToolsDir + "/backup")
	if len(entries) != 1 || !strings.HasPrefix(entries[0], "proxy-") {
		t.Fatalf("expected exactly one proxy-<unix seconds> backup directory, got: %v", entries)
	}
	backupDir := filepath.Join(cutoverTestToolsDir, "backup", entries[0])
	if got := readNodeFile(t, n, filepath.Join(backupDir, "nginx.conf")); string(got) != cutoverTestOldNginxConf {
		t.Fatalf("backed-up nginx.conf does not match the old file:\n got=%q\nwant=%q", got, cutoverTestOldNginxConf)
	}
	if got := readNodeFile(t, n, filepath.Join(backupDir, "nginx-proxy.yml")); string(got) != cutoverTestOldProxyManifest {
		t.Fatalf("backed-up nginx-proxy.yml does not match the old file:\n got=%q\nwant=%q", got, cutoverTestOldProxyManifest)
	}

	// —— 窗口内凭据：落盘且 0600 ——
	specPath := joinSpecPath(deps)
	st, statErr := os.Stat(filepath.Join(n.root, specPath))
	if statErr != nil {
		t.Fatalf("join credential must be written to disk when args.Join != nil: %v", statErr)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("join credential permissions should be 600, got %o", perm)
	}
	got, ok, err := readJoinSpec(deps)
	if err != nil || !ok || got != join {
		t.Fatalf("the stored credential must read back identically: ok=%v err=%v got=%+v", ok, err, got)
	}
}

// ---- 3. 方向性幂等：同一棵树连跑两次 --------------------------------------------------------

// TestCutoverIsDirectionallyIdempotent 锁住契约 §2.3 的核心语义：判断依据是**本地事实**，
// 不是"有没有做过"。第二次运行必须直接返回"已完成"，且不再动节点一下。
func TestCutoverIsDirectionallyIdempotent(t *testing.T) {
	n := cutoverGatedNode(t)
	env, calls := n.cutoverNodeEnv()
	deps := Deps{Node: env, Host: "192.0.2.31", ToolsDir: cutoverTestToolsDir}
	join := cutoverJoinSpec()

	if _, err := Cutover(context.Background(), deps, cutoverArgs(&join)); err != nil {
		t.Fatalf("first cutover failed: %v", err)
	}
	specPath := filepath.Join(n.root, joinSpecPath(deps))
	firstStat, err := os.Stat(specPath)
	if err != nil {
		t.Fatalf("first run should write the credential: %v", err)
	}
	firstBackups := env.ListDir(cutoverTestToolsDir + "/backup")

	// 节点真的被停过了：cutoverNodeEnv 的命令表模型会在 stop 之后把 is-active 改成 inactive。
	if got := env.Output(context.Background(), "systemctl", "is-active", "kubelet"); got != "inactive" {
		t.Fatalf("first cutover should stop kubelet; is-active reports %q", got)
	}
	// 重启计数：第二次运行不该再出现任何破坏性命令。
	before := len(*calls)

	res, err := Cutover(context.Background(), deps, cutoverArgs(&join))
	if err != nil {
		t.Fatalf("an already-removed old identity is **not an error** (this is the normal exit of this action); second run failed: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("retry should yield the same conclusion (actual final state), got: %+v", res)
	}
	for _, c := range (*calls)[before:] {
		for _, forbidden := range []string{"systemctl stop", "--runtime-endpoint", "nft delete", "ip link del"} {
			if strings.Contains(c, forbidden) {
				t.Fatalf("node must not be touched once completed, but %q was executed", c)
			}
		}
	}
	if got := env.ListDir(cutoverTestToolsDir + "/backup"); len(got) != len(firstBackups) {
		t.Fatalf("second run must not back up again; backup directories changed from %v to %v", firstBackups, got)
	}
	secondStat, err := os.Stat(specPath)
	if err != nil {
		t.Fatalf("credential should still exist: %v", err)
	}
	if !secondStat.ModTime().Equal(firstStat.ModTime()) {
		t.Fatalf("a credential with identical content must not be rewritten (mtime changed): %v → %v", firstStat.ModTime(), secondStat.ModTime())
	}
}

// ---- 4. 半途：无旧身份、代理仍指旧集群 → 只补做代理改指 -----------------------------------------

func TestCutoverHalfwayRepointsProxyOnly(t *testing.T) {
	n := cutoverGatedNode(t)
	env := n.node()
	// 走到一半的现场：身份已毁（kubelet.conf/ca.crt/bootstrap 都没了、kubelet 已停），
	// 但代理还指着源集群。
	for _, gone := range []string{cutoverKubeletConfPath, cutoverBootstrapConfPath, cutoverCACertPath} {
		if err := env.Remove(gone); err != nil {
			t.Fatalf("set up mid-way state failed: %v", err)
		}
	}
	n.cmd("systemctl is-active kubelet", "inactive\n")

	res, err := Cutover(context.Background(), cutoverTestDeps(n), cutoverArgs(nil))
	if err != nil {
		t.Fatalf("a mid-way state should be able to continue forward (only repoint the proxy): %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("result should be removed + repointed, got: %+v", res)
	}
	if strings.Contains(string(readNodeFile(t, n, cutoverNginxConfPath)), cutoverTestOldCP) {
		t.Fatal("proxy should have been repointed to the target")
	}
	// purge 被跳过的证据：这些文件只由 purge/清场删除，半途路径必须留下它们。
	for _, kept := range []string{
		filepath.Join(cutoverKubeletDir, "config.yaml"),
		filepath.Join(cutoverKubeletPkiDir, "kubelet-client-current.pem"),
		"/etc/cni/net.d/10-cilium.conf",
	} {
		if !env.FileExists(kept) {
			t.Fatalf("when the old identity is already gone only the proxy repoint should run; no cleanup/identity removal, but %s was deleted", kept)
		}
	}
}

// ---- 5. 凭据：nil 不落盘、也不报错 ---------------------------------------------------------

func TestCutoverWithoutJoinSpecIsDegradedButNotAnError(t *testing.T) {
	n := cutoverGatedNode(t)
	deps := cutoverTestDeps(n)

	res, err := Cutover(context.Background(), deps, cutoverArgs(nil))
	if err != nil {
		t.Fatalf("args.Join == nil is a degraded path and should not error: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("the degraded path should still complete the in-window node-side actions, got: %+v", res)
	}
	if deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("no credential should be written to disk when args.Join == nil")
	}
}

// ---- 6. 工具缺失：不失败，但要能说清跳过了什么 ------------------------------------------------

// TestCutoverHygieneSkipsMissingTools 直接验清场这一层。
//
// 为什么不走完整 Cutover 去验"nft 不在 PATH"：gate 把"没有 nft"判成硬失败（nftables 的
// kube-proxy 起不来），所以那种树在门禁就停了——这正是期望行为。缺工具的现实形态是
// "工具本来就不在这台机器上"，而门禁只关心它自己那几项；于是清场必须自己不依赖它们。
func TestCutoverHygieneSkipsMissingTools(t *testing.T) {
	n := cutoverGatedNode(t)
	delete(n.paths, "nft")
	delete(n.paths, "crictl")
	deps := cutoverTestDeps(n)

	rep, err := cutoverHygiene(context.Background(), deps)
	if err != nil {
		t.Fatalf("a missing tool should not fail cleanup: %v", err)
	}
	if !rep.StoppedKubelet {
		t.Fatal("kubelet is running; cleanup should stop it")
	}
	joined := strings.Join(rep.Skipped, "\n")
	for _, want := range []string{"nft is not installed", "crictl is not installed"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("skipped cleanup must state the reason (missing %q), got Skipped:\n%s", want, joined)
		}
	}
	// 缺 crictl 时容器清理被跳过，但文件系统层面的清理照做。
	if rep.RemovedContainers != 0 || rep.RemovedPodSandboxes != 0 {
		t.Fatalf("must not report cleaned containers/pods when crictl is absent: %+v", rep)
	}
	if deps.Node.FileExists("/etc/cni/net.d/10-cilium.conf") {
		t.Fatal("a missing crictl must not block CNI directory cleanup")
	}
}

// TestCutoverSucceedsWithoutCrictl 是"缺工具仍能走完整个 cutover"的端到端断言。
// crictl 不是门禁项，缺它只该少清一些容器，不该在窗口里失败。
func TestCutoverSucceedsWithoutCrictl(t *testing.T) {
	n := cutoverGatedNode(t)
	delete(n.paths, "crictl")
	deps := cutoverTestDeps(n)

	res, err := Cutover(context.Background(), deps, cutoverArgs(nil))
	if err != nil {
		t.Fatalf("missing crictl should not fail cutover: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("result should be removed + repointed, got: %+v", res)
	}
}

// ---- 7. 纯函数与参数校验 --------------------------------------------------------------------

func TestCutoverPureParsers(t *testing.T) {
	nftIn := `table ip filter
table inet cilium
table ip kube-proxy
garbage
table ip6 nat
`
	wantTables := []cutoverNftTable{
		{family: "ip", name: "filter"},
		{family: "inet", name: "cilium"},
		{family: "ip", name: "kube-proxy"},
		{family: "ip6", name: "nat"},
	}
	gotTables := cutoverParseNftTables(nftIn)
	if len(gotTables) != len(wantTables) {
		t.Fatalf("wrong number of parsed nft tables: %+v", gotTables)
	}
	for i := range wantTables {
		if gotTables[i] != wantTables[i] {
			t.Fatalf("table %d parsed incorrectly: got=%+v want=%+v", i, gotTables[i], wantTables[i])
		}
	}
	if cutoverIsOldClusterTable("filter") || !cutoverIsOldClusterTable("cilium") || !cutoverIsOldClusterTable("kube-proxy") {
		t.Fatal("the old-cluster nft table check must only match cilium / kube-proxy in table names")
	}

	linksIn := `1: lo: <LOOPBACK,UP> mtu 65536
2: eth0: <BROADCAST,MULTICAST,UP> mtu 1500
7: cilium_host@cilium_net: <BROADCAST,UP> mtu 1500
8: cilium_net@cilium_host: <BROADCAST,UP> mtu 1500
9: cilium_vxlan: <BROADCAST,UP> mtu 1500
10: lxc1234@if6: <BROADCAST,UP> mtu 1500
11: cni0: <BROADCAST,UP> mtu 1500
`
	gotLinks := cutoverParseCiliumLinks(linksIn)
	wantLinks := []string{"cilium_host", "cilium_net", "cilium_vxlan", "lxc1234"}
	if strings.Join(gotLinks, ",") != strings.Join(wantLinks, ",") {
		t.Fatalf("NIC selection wrong: got=%v want=%v", gotLinks, wantLinks)
	}
}

func TestCutoverRejectsUnusableArgs(t *testing.T) {
	n := cutoverGatedNode(t)
	deps := cutoverTestDeps(n)
	before := readNodeFile(t, n, cutoverNginxConfPath)

	bad := cutoverArgs(nil)
	bad.To.APIServer = "https:///nohost"
	if _, err := Cutover(context.Background(), deps, bad); err == nil {
		t.Fatal("must error when the target APIServer host cannot be parsed")
	}
	if string(readNodeFile(t, n, cutoverNginxConfPath)) != string(before) {
		t.Fatal("no files should be changed when arguments are invalid")
	}
}

// TestCutoverEmptyProxyImageIsRejectedBeforeTouchingAnything 锁住"镜像必须由节点给出"。
//
// 走到这条检查通常更早就会被门禁拦下（gate 对"清单在、镜像空"是硬失败）；这里是最后一道
// 保险：无论前面怎么变，都不允许拿空镜像去渲染静态 Pod——那会让 kubelet 在窗口里起不来。
func TestCutoverEmptyProxyImageIsRejectedBeforeTouchingAnything(t *testing.T) {
	n := cutoverGatedNode(t)
	// 清单里去掉 image 行 → ProxyImage 为空。
	n.write(cutoverProxyManifestPath, "apiVersion: v1\nkind: Pod\nmetadata:\n  name: nginx-proxy\n")
	deps := cutoverTestDeps(n)
	beforeConf := readNodeFile(t, n, cutoverNginxConfPath)
	beforeKubeletConf := readNodeFile(t, n, cutoverKubeletConfPath)

	_, err := Cutover(context.Background(), deps, cutoverArgs(&contract.JoinSpec{}))
	if err == nil {
		t.Fatal("must error when the proxy image cannot be read")
	}
	if !strings.Contains(err.Error(), "local gate did not pass") || !strings.Contains(err.Error(), "no files changed") {
		t.Fatalf("error must state that the gate blocked it and no files were changed: %v", err)
	}
	if string(readNodeFile(t, n, cutoverNginxConfPath)) != string(beforeConf) ||
		string(readNodeFile(t, n, cutoverKubeletConfPath)) != string(beforeKubeletConf) {
		t.Fatal("no files should be changed when the image is missing (and the old identity must not already be removed)")
	}
	if deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("a rejected run must not write credentials to disk")
	}
}

// TestCutoverFailureSaysWhereItStopped 锁住"失败要说清停在哪、节点现在什么状态"。
// 造一个 kubelet 停不下来的现场：hygiene 必须当场失败，而不是继续去删身份。
func TestCutoverFailureSaysWhereItStopped(t *testing.T) {
	n := cutoverGatedNode(t)
	delete(n.cmds, "systemctl stop kubelet") // cannot be stopped (command missing → execNotFound)
	deps := cutoverTestDeps(n)

	_, err := Cutover(context.Background(), deps, cutoverArgs(nil))
	if err == nil {
		t.Fatal("must fail when kubelet cannot be stopped")
	}
	for _, want := range []string{"hygiene", "node state", "does not roll back"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("failure message is missing %q, got:\n%v", want, err)
		}
	}
	// 停不下来就不该继续删身份：旧身份与旧集群是唯一的退路。
	if !deps.Node.FileExists(cutoverKubeletConfPath) {
		t.Fatal("purge must not continue after a cleanup failure (the old identity is the only way back)")
	}
}

// TestCutoverRenderIsPure 钉住渲染是纯函数：同样输入同样输出。
func TestCutoverRenderIsPure(t *testing.T) {
	a := cutoverRenderNginxConf([]string{cutoverTestTargetHost})
	b := cutoverRenderNginxConf([]string{cutoverTestTargetHost})
	if string(a) != string(b) {
		t.Fatal("identical input must render identical bytes")
	}
	if !strings.Contains(string(a), "    server "+cutoverTestTargetHost+":6443;\n") {
		t.Fatalf("upstream line wrong:\n%s", a)
	}
	if strings.Count(string(a), "server "+cutoverTestTargetHost) != 1 {
		t.Fatal("a single control plane should yield exactly one server line (no duplicates)")
	}
	pod := cutoverRenderNginxPod(cutoverTestProxyImage, "abc123")
	if !strings.Contains(string(pod), `nginx-cfg-checksum: "abc123"`) {
		t.Fatalf("checksum not written into the manifest:\n%s", pod)
	}
	if !strings.Contains(string(pod), "image: "+cutoverTestProxyImage) {
		t.Fatalf("image not written into the manifest:\n%s", pod)
	}
}

// TestCutoverRenderNginxConfSortsControlPlanes 钉住上游列表的两条硬要求：
//   - 全部控制面都要写进去（只写一个就是单点，而那发生在不可逆窗口里）；
//   - 顺序不影响字节（排序去重），否则同一批节点会渲染出不同 checksum。
func TestCutoverRenderNginxConfSortsControlPlanes(t *testing.T) {
	inOrder := []string{"192.0.2.21:6443", "192.0.2.22:6443"}
	shuffled := []string{"192.0.2.22:6443", "192.0.2.21:6443"}
	a := cutoverRenderNginxConf(inOrder)
	b := cutoverRenderNginxConf(shuffled)

	for _, host := range []string{"192.0.2.21", "192.0.2.22"} {
		if !strings.Contains(string(a), "    server "+host+":6443;\n") {
			t.Fatalf("control plane %s should be written into upstream:\n%s", host, a)
		}
	}
	if string(a) != string(b) {
		t.Fatalf("out-of-order input must render identical bytes:\n got=%q\nwant=%q", b, a)
	}
	if strings.Index(string(a), "192.0.2.21") > strings.Index(string(a), "192.0.2.22") {
		t.Fatalf("upstream must be sorted (otherwise the checksum would diverge with delivery order):\n%s", a)
	}

	// 去重：同一个控制面给两次也只写一行。
	dup := cutoverRenderNginxConf([]string{"192.0.2.21:6443", "192.0.2.21:6443"})
	if strings.Count(string(dup), "server 192.0.2.21:6443;") != 1 {
		t.Fatalf("duplicate control planes should be deduplicated:\n%s", dup)
	}
}

// TestCutoverTargetUpstreams 钉住取值：ControlPlanes 优先，为空才回落到 APIServer。
func TestCutoverTargetUpstreams(t *testing.T) {
	// ControlPlanes 非空：只用它，APIServer 不参与（哪怕它还指着别的地址）。
	got, err := cutoverTargetUpstreams(contract.TargetRef{
		APIServer:     "https://192.0.2.21:6443",
		ControlPlanes: []string{"192.0.2.22:6443", "https://192.0.2.23:6443"},
	})
	if err != nil {
		t.Fatalf("parsing control planes failed: %v", err)
	}
	if strings.Join(got, ",") != "192.0.2.22,192.0.2.23" {
		t.Fatalf("ControlPlanes should take priority and keep only the host part, got: %v", got)
	}

	// ControlPlanes 为空：回落到单个 APIServer（退化情形）。
	got, err = cutoverTargetUpstreams(contract.TargetRef{APIServer: "https://192.0.2.21:6443"})
	if err != nil {
		t.Fatalf("fallback to APIServer failed: %v", err)
	}
	if strings.Join(got, ",") != "192.0.2.21" {
		t.Fatalf("when ControlPlanes is empty it should fall back to the single APIServer entry, got: %v", got)
	}

	// 两边都给不出主机：必须报错（不能渲染空 upstream）。
	if _, err := cutoverTargetUpstreams(contract.TargetRef{}); err == nil {
		t.Fatal("must error when both are empty")
	}
	if _, err := cutoverTargetUpstreams(contract.TargetRef{ControlPlanes: []string{""}}); err == nil {
		t.Fatal("must error when a ControlPlanes entry has no parsable host")
	}
}

// TestCutoverRepointsToAllControlPlanes 是端到端的那一目：两个控制面（乱序）下发后，
// 节点上的 nginx.conf 两个都在；紧接着重跑（代理已指目标）必须直接短路，不再动节点。
func TestCutoverRepointsToAllControlPlanes(t *testing.T) {
	n := cutoverGatedNode(t)
	env, calls := n.cutoverNodeEnv()
	deps := Deps{Node: env, Host: "192.0.2.31", ToolsDir: cutoverTestToolsDir}
	args := cutoverArgs(nil)
	args.To.ControlPlanes = []string{"192.0.2.22:6443", "192.0.2.21:6443"}

	res, err := Cutover(context.Background(), deps, args)
	if err != nil {
		t.Fatalf("multi-control-plane cutover should not fail: %v", err)
	}
	if !res.ProxyRepointed {
		t.Fatalf("all control planes should be repointed at the end, got: %+v", res)
	}
	conf := string(readNodeFile(t, n, cutoverNginxConfPath))
	for _, host := range []string{"192.0.2.21", "192.0.2.22"} {
		if !strings.Contains(conf, "    server "+host+":6443;\n") {
			t.Fatalf("control plane %s should be in nginx.conf:\n%s", host, conf)
		}
	}
	sum := sha256.Sum256([]byte(conf))
	manifest := string(readNodeFile(t, n, cutoverProxyManifestPath))
	if !strings.Contains(manifest, `nginx-cfg-checksum: "`+hex.EncodeToString(sum[:])+`"`) {
		t.Fatal("the checksum rendered for multiple control planes must also equal sha256 of the actual nginx.conf")
	}

	before := len(*calls)
	if _, err := Cutover(context.Background(), deps, args); err != nil {
		t.Fatalf("a rerun should return completed directly: %v", err)
	}
	for _, c := range (*calls)[before:] {
		for _, forbidden := range []string{"systemctl stop", "--runtime-endpoint", "nft delete", "ip link del"} {
			if strings.Contains(c, forbidden) {
				t.Fatalf("node must not be touched once the proxy points at all control planes, but %q was executed", c)
			}
		}
	}
}

// TestCutoverEmptyToolsDirIsRejected 是一个便宜但重要的护栏：备份与凭据都必须落在节点上的
// 固定目录；ToolsDir 为空会让它们落到进程当前目录（窗口内"必须在本机"的东西就丢了）。
func TestCutoverEmptyToolsDirIsRejected(t *testing.T) {
	n := cutoverGatedNode(t)
	deps := Deps{Node: n.node(), Host: "192.0.2.31", ToolsDir: ""}

	_, err := Cutover(context.Background(), deps, cutoverArgs(nil))
	if err == nil {
		t.Fatal("must refuse to run when ToolsDir is empty")
	}
	if !strings.Contains(err.Error(), "ToolsDir") {
		t.Fatalf("error must name ToolsDir, got: %v", err)
	}
}

// ---- 8. 破坏性阶段中途失败后的重跑收敛（I5 幂等 / I6 顺序 / I2 凭据先于窗口）-------------------
//
// 故障注入的接缝：deps.Node 是具体类型 *nodeio.Env，Remove / WriteFile 没有可替换的函数字段，
// 包装不了。这里用**非空目录**占住目标路径：unlink / rename 对它必然失败（ENOTEMPTY / EISDIR），
// 与 uid 无关（CI 可能以 root 跑，chmod 不可靠），且 nodeio 不会把它当成"不存在"吞掉。
// 清除故障 = 删掉这个目录。

// cutoverBlockPath 让 path 上的 Remove / WriteFile 必然失败，返回清除故障的函数。
func cutoverBlockPath(t *testing.T, n *fakeNode, path string) (clear func()) {
	t.Helper()
	full := filepath.Join(n.root, path)
	if err := os.RemoveAll(full); err != nil {
		t.Fatalf("clear %s before blocking it failed: %v", path, err)
	}
	if err := os.MkdirAll(full, 0o755); err != nil {
		t.Fatalf("block %s failed: %v", path, err)
	}
	if err := os.WriteFile(filepath.Join(full, "blocker"), []byte("x"), 0o644); err != nil {
		t.Fatalf("block %s failed: %v", path, err)
	}
	return func() {
		if err := os.RemoveAll(full); err != nil {
			t.Fatalf("clear the fault on %s failed: %v", path, err)
		}
	}
}

// cutoverTreeSnapshot 把节点树压成 路径 → 类型/权限/内容。不含备份目录：备份名带时间戳，每次都不同，
// 备份本身由各用例单独断言。
func cutoverTreeSnapshot(t *testing.T, n *fakeNode) map[string]string {
	t.Helper()
	backupRel := filepath.Join(strings.TrimPrefix(cutoverTestToolsDir, "/"), "backup")
	snap := map[string]string{}
	err := filepath.WalkDir(n.root, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(n.root, p)
		if err != nil || rel == "." {
			return err
		}
		if rel == backupRel {
			return filepath.SkipDir
		}
		info, err := de.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			snap[rel] = "dir"
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		snap[rel] = fmt.Sprintf("%v\n%s", info.Mode().Perm(), data)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot node tree failed: %v", err)
	}
	return snap
}

// cutoverAssertSameTree 断言重跑后的节点树与"一次成功"逐项相同（路径集合、权限、内容）。
func cutoverAssertSameTree(t *testing.T, got, want map[string]string) {
	t.Helper()
	var diffs []string
	for p, w := range want {
		if g, ok := got[p]; !ok {
			diffs = append(diffs, "missing "+p)
		} else if g != w {
			diffs = append(diffs, "differs "+p)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			diffs = append(diffs, "extra "+p)
		}
	}
	sort.Strings(diffs)
	if len(diffs) > 0 {
		t.Fatalf("rerun did not converge to the same node state as one successful run:\n  %s", strings.Join(diffs, "\n  "))
	}
}

// cutoverOneSuccessfulRunTree 给出参照：同一棵树只跑一次且成功时的节点树。
func cutoverOneSuccessfulRunTree(t *testing.T, join contract.JoinSpec) map[string]string {
	t.Helper()
	ref := cutoverGatedNode(t)
	if _, err := Cutover(context.Background(), cutoverTestDeps(ref), cutoverArgs(&join)); err != nil {
		t.Fatalf("reference run (one successful cutover) failed: %v", err)
	}
	return cutoverTreeSnapshot(t, ref)
}

// TestCutoverPurgeFailureConvergesOnRerun 在 purge 的首步、判据文件删除前最后一步与三个判据文件上分别注入失败。
// 失败必须说清停在 purge、kubelet 已停、代理未改指（I6：purge 之前不许改代理）；
// 清除故障后重跑必须收敛到与一次成功完全相同的节点状态（I5）。
func TestCutoverPurgeFailureConvergesOnRerun(t *testing.T) {
	join := cutoverJoinSpec()
	cases := []struct{ name, path string }{
		{"first removal (ca.key)", filepath.Join(cutoverCertDir, "ca.key")},
		{"end of first removal batch (/var/lib/kubelet/bootstrap-kubelet.conf)", filepath.Join(cutoverKubeletDir, "bootstrap-kubelet.conf")},
		{"marker removal (kubelet.conf)", cutoverKubeletConfPath},
		{"marker removal (/etc/kubernetes/bootstrap-kubelet.conf)", cutoverBootstrapConfPath},
		{"marker removal (/etc/kubernetes/ssl/ca.crt)", cutoverCACertPath},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := cutoverOneSuccessfulRunTree(t, join)

			n := cutoverGatedNode(t)
			deps := cutoverTestDeps(n)
			clearFault := cutoverBlockPath(t, n, tc.path)
			_, err := Cutover(context.Background(), deps, cutoverArgs(&join))
			if err == nil {
				t.Fatalf("a blocked removal of %s must fail the cutover", tc.path)
			}
			for _, w := range []string{`stopped at "purge old identity"`, "delete old identity file " + tc.path, "kubelet stopped", "proxy not repointed", "does not roll back"} {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("failure must say where it stopped (missing %q), got:\n%v", w, err)
				}
			}
			if got := deps.Node.Output(context.Background(), "systemctl", "is-active", "kubelet"); got != "inactive" {
				t.Fatalf("kubelet must stay stopped after a purge failure, is-active reports %q", got)
			}
			if got := readNodeFile(t, n, cutoverNginxConfPath); string(got) != cutoverTestOldNginxConf {
				t.Fatalf("proxy must not be repointed before purge succeeds (I6), nginx.conf changed:\n%s", got)
			}
			if got := readNodeFile(t, n, cutoverProxyManifestPath); string(got) != cutoverTestOldProxyManifest {
				t.Fatalf("proxy manifest must not change before purge succeeds (I6), got:\n%s", got)
			}
			if deps.Node.FileExists(joinSpecPath(deps)) {
				t.Fatal("no credential should be written before the window's destructive steps succeed")
			}

			clearFault()
			res, err := Cutover(context.Background(), deps, cutoverArgs(&join))
			if err != nil {
				t.Fatalf("rerun after clearing the fault must converge: %v", err)
			}
			if !res.OldIdentityRemoved || !res.ProxyRepointed {
				t.Fatalf("rerun should report removed + repointed, got: %+v", res)
			}
			cutoverAssertSameTree(t, cutoverTreeSnapshot(t, n), want)
		})
	}
}

// TestCutoverCredentialWriteFailureConvergesOnRerun 是窗口里最窄的一段：身份已毁、代理已改指，
// 凭据写入失败。重跑必须只补凭据（不再动节点），最终凭据 0600 且内容完整（I2）。
func TestCutoverCredentialWriteFailureConvergesOnRerun(t *testing.T) {
	join := cutoverJoinSpec()
	want := cutoverOneSuccessfulRunTree(t, join)

	n := cutoverGatedNode(t)
	env, calls := n.cutoverNodeEnv()
	deps := Deps{Node: env, Host: "192.0.2.31", ToolsDir: cutoverTestToolsDir}
	clearFault := cutoverBlockPath(t, n, joinSpecPath(deps))
	_, err := Cutover(context.Background(), deps, cutoverArgs(&join))
	if err == nil {
		t.Fatal("a failed credential write must fail the cutover")
	}
	for _, w := range []string{`stopped at "write local join credentials"`, "old identity removed", "proxy repointed", "local join credentials not written", "does not roll back"} {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("failure must say where it stopped (missing %q), got:\n%v", w, err)
		}
	}
	if entries := env.ListDir(cutoverTestToolsDir); containsPrefix(entries, ".nodeferry-tmp-") {
		t.Fatalf("a failed credential write must not leave a temp file behind: %v", entries)
	}

	before := len(*calls)
	clearFault()
	res, err := Cutover(context.Background(), deps, cutoverArgs(&join))
	if err != nil {
		t.Fatalf("rerun must only fill in the credential and converge: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("rerun should report removed + repointed, got: %+v", res)
	}
	for _, c := range (*calls)[before:] {
		for _, forbidden := range []string{"systemctl stop", "--runtime-endpoint", "nft delete", "ip link del"} {
			if strings.Contains(c, forbidden) {
				t.Fatalf("rerun must not touch the node again to fill in the credential, but %q was executed", c)
			}
		}
	}
	st, err := os.Stat(filepath.Join(n.root, joinSpecPath(deps)))
	if err != nil {
		t.Fatalf("credential must exist after rerun: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credential permissions should be 600, got %o", perm)
	}
	if got, ok, err := readJoinSpec(deps); err != nil || !ok || got != join {
		t.Fatalf("credential must read back identically after rerun: ok=%v err=%v got=%+v", ok, err, got)
	}
	cutoverAssertSameTree(t, cutoverTreeSnapshot(t, n), want)
}

// TestCutoverBackupFailureBeforeRepointConverges 在代理备份失败、改指之前（身份已毁）注入故障。
// 注：严格的"备份之后、改指之前"无法用现有接缝注入——改指写的 nginx.conf 同时就是备份的读取源，
// 让它写失败的占位会先让备份读失败。这里取紧邻的可注入点：备份目录 backup 被占成文件。
// 断言：失败时代理未动；重跑后只有一份备份，且备份是**改指前**的原文件（没有被改指后的内容覆盖）。
func TestCutoverBackupFailureBeforeRepointConverges(t *testing.T) {
	join := cutoverJoinSpec()
	want := cutoverOneSuccessfulRunTree(t, join)

	n := cutoverGatedNode(t)
	deps := cutoverTestDeps(n)
	blocker := filepath.Join(n.root, cutoverTestToolsDir, "backup")
	if err := os.MkdirAll(filepath.Dir(blocker), 0o755); err != nil {
		t.Fatalf("prepare tools dir failed: %v", err)
	}
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("block backup dir failed: %v", err)
	}
	_, err := Cutover(context.Background(), deps, cutoverArgs(&join))
	if err == nil {
		t.Fatal("a failed backup must fail the cutover")
	}
	for _, w := range []string{`stopped at "back up the existing proxy config"`, "old identity removed", "proxy not repointed"} {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("failure must say where it stopped (missing %q), got:\n%v", w, err)
		}
	}
	if got := readNodeFile(t, n, cutoverNginxConfPath); string(got) != cutoverTestOldNginxConf {
		t.Fatalf("proxy must not be repointed when its backup failed, nginx.conf changed:\n%s", got)
	}

	if err := os.Remove(blocker); err != nil {
		t.Fatalf("clear the fault failed: %v", err)
	}
	if _, err := Cutover(context.Background(), deps, cutoverArgs(&join)); err != nil {
		t.Fatalf("rerun after clearing the fault must converge: %v", err)
	}
	backups := deps.Node.ListDir(cutoverTestToolsDir + "/backup")
	if len(backups) != 1 {
		t.Fatalf("rerun must leave exactly one backup directory, got: %v", backups)
	}
	if got := readNodeFile(t, n, filepath.Join(cutoverTestToolsDir, "backup", backups[0], "nginx.conf")); string(got) != cutoverTestOldNginxConf {
		t.Fatalf("backup must hold the pre-repoint original, not the repointed content:\n%s", got)
	}
	cutoverAssertSameTree(t, cutoverTreeSnapshot(t, n), want)
}

// TestCutoverPurgesKubeletConfBackup 验证 join 改写 server 时留下的 kubelet.conf.bak-*
// 凭据备份会在 cutover 清除旧身份时一并删除，不残留在 /etc/kubernetes/ 下。
func TestCutoverPurgesKubeletConfBackup(t *testing.T) {
	n := cutoverGatedNode(t)
	backupPath := filepath.Join(cutoverKubeConfDir, "kubelet.conf.bak-1700000000")
	n.write(backupPath, "apiVersion: v1\nkind: Config\nserver: https://192.0.2.99:6443\n")

	env, _ := n.cutoverNodeEnv()
	deps := Deps{Node: env, Host: "192.0.2.31", ToolsDir: cutoverTestToolsDir}
	join := cutoverJoinSpec()

	res, err := Cutover(context.Background(), deps, cutoverArgs(&join))
	if err != nil {
		t.Fatalf("cutover should not fail: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("cutover should report old identity removed + proxy repointed, got: %+v", res)
	}
	if env.FileExists(backupPath) {
		t.Fatalf("%s should be deleted when cutover purges old identity", backupPath)
	}
	if !env.FileExists(cutoverKubeletEnvPath) || !env.FileExists(cutoverKubeletConfigPath) {
		t.Fatal("cutover must still keep kubelet.env and kubelet-config.yaml")
	}
}

func containsPrefix(items []string, prefix string) bool {
	for _, s := range items {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}
