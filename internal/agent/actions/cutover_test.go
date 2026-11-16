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
	"math/big"
	"os"
	"path/filepath"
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
		t.Fatalf("生成测试密钥失败: %v", err)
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
		t.Fatalf("签发测试证书失败: %v", err)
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
		t.Fatalf("造 runc 失败: %v", err)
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
		t.Fatalf("读 %s 失败: %v", path, err)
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
		t.Fatal("门禁不过时必须报错")
	}
	if !strings.Contains(err.Error(), "local gate did not pass") || !strings.Contains(err.Error(), "no files changed") {
		t.Fatalf("错误信息必须点明是门禁拦下且未改动任何文件，实际: %v", err)
	}
	if res != (contract.CutoverResult{}) {
		t.Fatalf("门禁不过时结果必须是零值，实际: %+v", res)
	}
	if got := readNodeFile(t, n, "/etc/nginx/nginx.conf"); string(got) != string(beforeConf) {
		t.Fatalf("门禁不过时 nginx.conf 被改了:\n got=%q\nwant=%q", got, beforeConf)
	}
	if got := readNodeFile(t, n, "/etc/kubernetes/kubelet.conf"); string(got) != string(beforeKubeletConf) {
		t.Fatalf("门禁不过时 kubelet.conf 被改了:\n got=%q\nwant=%q", got, beforeKubeletConf)
	}
	if n.node().DirExists(cutoverTestToolsDir + "/backup") {
		t.Fatal("门禁不过时不该建备份目录")
	}
	if n.node().FileExists(filepath.Join(cutoverTestToolsDir, joinSpecFile)) {
		t.Fatal("门禁不过时不该写 join 凭据")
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
		t.Fatalf("通过的树上 cutover 不该失败: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("收尾状态应为 旧身份已删 + 代理已改指，实际: %+v", res)
	}

	// —— 清场：命令层面钉死"确实动手了，且用的是固定 endpoint" ——
	mustCall := func(line string) {
		t.Helper()
		for _, c := range *calls {
			if c == line {
				return
			}
		}
		t.Fatalf("没有执行 %q；已执行的命令:\n  %s", line, strings.Join(*calls, "\n  "))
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
			t.Fatalf("清场后 %s 应已删除", gone)
		}
	}
	if !env.DirExists("/etc/cni/net.d") {
		t.Fatal("只清空 /etc/cni/net.d 的内容，目录本身必须保留（下一轮门禁要用）")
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
			t.Fatalf("purge 后 %s 应已删除", gone)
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
			t.Fatalf("purge 必须保留 %s", kept)
		}
	}

	// —— 改指：渲染 + 备份 + checksum ——
	conf := string(readNodeFile(t, n, cutoverNginxConfPath))
	if !strings.Contains(conf, "    server "+cutoverTestTargetHost+":6443;\n") {
		t.Fatalf("nginx.conf 的 upstream 应指向目标 %s，实际:\n%s", cutoverTestTargetHost, conf)
	}
	if strings.Contains(conf, cutoverTestOldCP) {
		t.Fatalf("nginx.conf 里不该再出现旧控制面地址 %s:\n%s", cutoverTestOldCP, conf)
	}
	if !strings.Contains(conf, "listen        127.0.0.1:6443;") {
		t.Fatalf("模板必须逐字对齐（listen 行不见了）:\n%s", conf)
	}

	// checksum 独立算一遍：不调实现里的任何函数。
	sum := sha256.Sum256([]byte(conf))
	manifest := string(readNodeFile(t, n, cutoverProxyManifestPath))
	if !strings.Contains(manifest, `nginx-cfg-checksum: "`+hex.EncodeToString(sum[:])+`"`) {
		t.Fatalf("清单里的 checksum 必须等于实际 nginx.conf 的 sha256(%s)，实际清单:\n%s",
			hex.EncodeToString(sum[:]), manifest)
	}
	if !strings.Contains(manifest, "image: "+cutoverTestProxyImage) {
		t.Fatalf("清单镜像应取节点事实里的 %s，实际:\n%s", cutoverTestProxyImage, manifest)
	}

	// 备份：旧文件副本，内容与被覆盖前逐字节一致。
	entries := env.ListDir(cutoverTestToolsDir + "/backup")
	if len(entries) != 1 || !strings.HasPrefix(entries[0], "proxy-") {
		t.Fatalf("应恰好有一个 proxy-<unix秒> 备份目录，实际: %v", entries)
	}
	backupDir := filepath.Join(cutoverTestToolsDir, "backup", entries[0])
	if got := readNodeFile(t, n, filepath.Join(backupDir, "nginx.conf")); string(got) != cutoverTestOldNginxConf {
		t.Fatalf("备份的 nginx.conf 与旧文件不一致:\n got=%q\nwant=%q", got, cutoverTestOldNginxConf)
	}
	if got := readNodeFile(t, n, filepath.Join(backupDir, "nginx-proxy.yml")); string(got) != cutoverTestOldProxyManifest {
		t.Fatalf("备份的 nginx-proxy.yml 与旧文件不一致:\n got=%q\nwant=%q", got, cutoverTestOldProxyManifest)
	}

	// —— 窗口内凭据：落盘且 0600 ——
	specPath := joinSpecPath(deps)
	st, statErr := os.Stat(filepath.Join(n.root, specPath))
	if statErr != nil {
		t.Fatalf("args.Join != nil 时必须落盘 join 凭据: %v", statErr)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("join 凭据权限应为 600，实际 %o", perm)
	}
	got, ok, err := readJoinSpec(deps)
	if err != nil || !ok || got != join {
		t.Fatalf("落盘的凭据必须能读回同一份: ok=%v err=%v got=%+v", ok, err, got)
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
		t.Fatalf("第一次 cutover 失败: %v", err)
	}
	specPath := filepath.Join(n.root, joinSpecPath(deps))
	firstStat, err := os.Stat(specPath)
	if err != nil {
		t.Fatalf("第一次应写入凭据: %v", err)
	}
	firstBackups := env.ListDir(cutoverTestToolsDir + "/backup")

	// 节点真的被停过了：cutoverNodeEnv 的命令表模型会在 stop 之后把 is-active 改成 inactive。
	if got := env.Output(context.Background(), "systemctl", "is-active", "kubelet"); got != "inactive" {
		t.Fatalf("第一次 cutover 应把 kubelet 停掉，is-active 实际为 %q", got)
	}
	// 重启计数：第二次运行不该再出现任何破坏性命令。
	before := len(*calls)

	res, err := Cutover(context.Background(), deps, cutoverArgs(&join))
	if err != nil {
		t.Fatalf("旧身份已不存在**不是错误**（这正是本动作的正常出口），第二次运行失败: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("重试应得到同样的结论（收尾实际状态），实际: %+v", res)
	}
	for _, c := range (*calls)[before:] {
		for _, forbidden := range []string{"systemctl stop", "--runtime-endpoint", "nft delete", "ip link del"} {
			if strings.Contains(c, forbidden) {
				t.Fatalf("已完成状态下不该再动节点，却执行了 %q", c)
			}
		}
	}
	if got := env.ListDir(cutoverTestToolsDir + "/backup"); len(got) != len(firstBackups) {
		t.Fatalf("第二次不该再备份，备份目录从 %v 变成 %v", firstBackups, got)
	}
	secondStat, err := os.Stat(specPath)
	if err != nil {
		t.Fatalf("凭据应仍在: %v", err)
	}
	if !secondStat.ModTime().Equal(firstStat.ModTime()) {
		t.Fatalf("内容一致的凭据不该被重写（mtime 变了）: %v → %v", firstStat.ModTime(), secondStat.ModTime())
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
			t.Fatalf("造半途现场失败: %v", err)
		}
	}
	n.cmd("systemctl is-active kubelet", "inactive\n")

	res, err := Cutover(context.Background(), cutoverTestDeps(n), cutoverArgs(nil))
	if err != nil {
		t.Fatalf("半途现场应能继续向前（只补代理改指）: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("结果应为 已删 + 已改指，实际: %+v", res)
	}
	if strings.Contains(string(readNodeFile(t, n, cutoverNginxConfPath)), cutoverTestOldCP) {
		t.Fatal("代理应已改指目标")
	}
	// purge 被跳过的证据：这些文件只由 purge/清场删除，半途路径必须留下它们。
	for _, kept := range []string{
		filepath.Join(cutoverKubeletDir, "config.yaml"),
		filepath.Join(cutoverKubeletPkiDir, "kubelet-client-current.pem"),
		"/etc/cni/net.d/10-cilium.conf",
	} {
		if !env.FileExists(kept) {
			t.Fatalf("旧身份已不在时只补代理改指，不该再清场/清身份，但 %s 被删了", kept)
		}
	}
}

// ---- 5. 凭据：nil 不落盘、也不报错 ---------------------------------------------------------

func TestCutoverWithoutJoinSpecIsDegradedButNotAnError(t *testing.T) {
	n := cutoverGatedNode(t)
	deps := cutoverTestDeps(n)

	res, err := Cutover(context.Background(), deps, cutoverArgs(nil))
	if err != nil {
		t.Fatalf("args.Join == nil 是退化路径，不该报错: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("退化路径仍应完成窗口内的节点侧动作，实际: %+v", res)
	}
	if deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("args.Join == nil 时不该落盘任何凭据")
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
		t.Fatalf("缺工具不该让清场失败: %v", err)
	}
	if !rep.StoppedKubelet {
		t.Fatal("kubelet 在跑，清场应把它停掉")
	}
	joined := strings.Join(rep.Skipped, "\n")
	for _, want := range []string{"nft is not installed", "crictl is not installed"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("跳过的清理必须写清原因（缺 %q），实际 Skipped:\n%s", want, joined)
		}
	}
	// 缺 crictl 时容器清理被跳过，但文件系统层面的清理照做。
	if rep.RemovedContainers != 0 || rep.RemovedPodSandboxes != 0 {
		t.Fatalf("crictl 不在时不该报告清理过容器/Pod: %+v", rep)
	}
	if deps.Node.FileExists("/etc/cni/net.d/10-cilium.conf") {
		t.Fatal("crictl 缺失不该连累 CNI 目录清理")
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
		t.Fatalf("没有 crictl 不该让 cutover 失败: %v", err)
	}
	if !res.OldIdentityRemoved || !res.ProxyRepointed {
		t.Fatalf("结果应为 已删 + 已改指，实际: %+v", res)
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
		t.Fatalf("nft 表解析条数不对: %+v", gotTables)
	}
	for i := range wantTables {
		if gotTables[i] != wantTables[i] {
			t.Fatalf("第 %d 张表解析不对: got=%+v want=%+v", i, gotTables[i], wantTables[i])
		}
	}
	if cutoverIsOldClusterTable("filter") || !cutoverIsOldClusterTable("cilium") || !cutoverIsOldClusterTable("kube-proxy") {
		t.Fatal("旧集群 nft 表的判据只认表名里的 cilium / kube-proxy")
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
		t.Fatalf("网卡挑选不对: got=%v want=%v", gotLinks, wantLinks)
	}
}

func TestCutoverRejectsUnusableArgs(t *testing.T) {
	n := cutoverGatedNode(t)
	deps := cutoverTestDeps(n)
	before := readNodeFile(t, n, cutoverNginxConfPath)

	bad := cutoverArgs(nil)
	bad.To.APIServer = "https:///nohost"
	if _, err := Cutover(context.Background(), deps, bad); err == nil {
		t.Fatal("目标 APIServer 解析不出主机时必须报错")
	}
	if string(readNodeFile(t, n, cutoverNginxConfPath)) != string(before) {
		t.Fatal("参数不合法时不该改任何文件")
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
		t.Fatal("读不出代理镜像时必须报错")
	}
	if !strings.Contains(err.Error(), "local gate did not pass") || !strings.Contains(err.Error(), "no files changed") {
		t.Fatalf("错误信息必须说清是门禁拦下且未改动任何文件: %v", err)
	}
	if string(readNodeFile(t, n, cutoverNginxConfPath)) != string(beforeConf) ||
		string(readNodeFile(t, n, cutoverKubeletConfPath)) != string(beforeKubeletConf) {
		t.Fatal("镜像缺失时不该改任何文件（更不该已经删了旧身份）")
	}
	if deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("被拒绝的执行不该落盘凭据")
	}
}

// TestCutoverFailureSaysWhereItStopped 锁住"失败要说清停在哪、节点现在什么状态"。
// 造一个 kubelet 停不下来的现场：hygiene 必须当场失败，而不是继续去删身份。
func TestCutoverFailureSaysWhereItStopped(t *testing.T) {
	n := cutoverGatedNode(t)
	delete(n.cmds, "systemctl stop kubelet") // 停不下来（命令缺失 → execNotFound）
	deps := cutoverTestDeps(n)

	_, err := Cutover(context.Background(), deps, cutoverArgs(nil))
	if err == nil {
		t.Fatal("kubelet 停不下来时必须失败")
	}
	for _, want := range []string{"hygiene", "node state", "does not roll back"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("失败信息缺少 %q，实际:\n%v", want, err)
		}
	}
	// 停不下来就不该继续删身份：旧身份与旧集群是唯一的退路。
	if !deps.Node.FileExists(cutoverKubeletConfPath) {
		t.Fatal("清场失败时不该继续 purge（旧身份是唯一的退路）")
	}
}

// TestCutoverRenderIsPure 钉住渲染是纯函数：同样输入同样输出。
func TestCutoverRenderIsPure(t *testing.T) {
	a := cutoverRenderNginxConf([]string{cutoverTestTargetHost})
	b := cutoverRenderNginxConf([]string{cutoverTestTargetHost})
	if string(a) != string(b) {
		t.Fatal("同样的输入必须渲染出同样的字节")
	}
	if !strings.Contains(string(a), "    server "+cutoverTestTargetHost+":6443;\n") {
		t.Fatalf("upstream 行不对:\n%s", a)
	}
	if strings.Count(string(a), "server "+cutoverTestTargetHost) != 1 {
		t.Fatal("一个控制面就只该有一行 server（不能重复）")
	}
	pod := cutoverRenderNginxPod(cutoverTestProxyImage, "abc123")
	if !strings.Contains(string(pod), `nginx-cfg-checksum: "abc123"`) {
		t.Fatalf("checksum 没写进清单:\n%s", pod)
	}
	if !strings.Contains(string(pod), "image: "+cutoverTestProxyImage) {
		t.Fatalf("镜像没写进清单:\n%s", pod)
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
			t.Fatalf("控制面 %s 应写进 upstream:\n%s", host, a)
		}
	}
	if string(a) != string(b) {
		t.Fatalf("乱序输入必须渲染出同一份字节:\n got=%q\nwant=%q", b, a)
	}
	if strings.Index(string(a), "192.0.2.21") > strings.Index(string(a), "192.0.2.22") {
		t.Fatalf("upstream 必须有序（否则 checksum 会随下发顺序分叉）:\n%s", a)
	}

	// 去重：同一个控制面给两次也只写一行。
	dup := cutoverRenderNginxConf([]string{"192.0.2.21:6443", "192.0.2.21:6443"})
	if strings.Count(string(dup), "server 192.0.2.21:6443;") != 1 {
		t.Fatalf("重复的控制面应去重:\n%s", dup)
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
		t.Fatalf("解析控制面失败: %v", err)
	}
	if strings.Join(got, ",") != "192.0.2.22,192.0.2.23" {
		t.Fatalf("ControlPlanes 应优先且只取主机部分，实际: %v", got)
	}

	// ControlPlanes 为空：回落到单个 APIServer（退化情形）。
	got, err = cutoverTargetUpstreams(contract.TargetRef{APIServer: "https://192.0.2.21:6443"})
	if err != nil {
		t.Fatalf("回落 APIServer 失败: %v", err)
	}
	if strings.Join(got, ",") != "192.0.2.21" {
		t.Fatalf("ControlPlanes 为空时应回落成 APIServer 单个入口，实际: %v", got)
	}

	// 两边都给不出主机：必须报错（不能渲染空 upstream）。
	if _, err := cutoverTargetUpstreams(contract.TargetRef{}); err == nil {
		t.Fatal("两边都为空时必须报错")
	}
	if _, err := cutoverTargetUpstreams(contract.TargetRef{ControlPlanes: []string{""}}); err == nil {
		t.Fatal("ControlPlanes 里有解析不出主机的项时必须报错")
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
		t.Fatalf("多控制面 cutover 不该失败: %v", err)
	}
	if !res.ProxyRepointed {
		t.Fatalf("收尾时应已改指全部控制面，实际: %+v", res)
	}
	conf := string(readNodeFile(t, n, cutoverNginxConfPath))
	for _, host := range []string{"192.0.2.21", "192.0.2.22"} {
		if !strings.Contains(conf, "    server "+host+":6443;\n") {
			t.Fatalf("控制面 %s 应在 nginx.conf 里:\n%s", host, conf)
		}
	}
	sum := sha256.Sum256([]byte(conf))
	manifest := string(readNodeFile(t, n, cutoverProxyManifestPath))
	if !strings.Contains(manifest, `nginx-cfg-checksum: "`+hex.EncodeToString(sum[:])+`"`) {
		t.Fatal("多控制面渲染的 checksum 也必须等于实际 nginx.conf 的 sha256")
	}

	before := len(*calls)
	if _, err := Cutover(context.Background(), deps, args); err != nil {
		t.Fatalf("重跑应直接返回已完成: %v", err)
	}
	for _, c := range (*calls)[before:] {
		for _, forbidden := range []string{"systemctl stop", "--runtime-endpoint", "nft delete", "ip link del"} {
			if strings.Contains(c, forbidden) {
				t.Fatalf("代理已指全部控制面时不该再动节点，却执行了 %q", c)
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
		t.Fatal("ToolsDir 为空时必须拒绝执行")
	}
	if !strings.Contains(err.Error(), "ToolsDir") {
		t.Fatalf("错误信息必须点明 ToolsDir，实际: %v", err)
	}
}
