package actions

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
)

const resetTestToolsDir = "/var/lib/nodeferry/tools"

// resetTestJoinSpecPath 是 join 凭据在节点内的路径（与 joinspec.go 的约定一致）。
const resetTestJoinSpecPath = resetTestToolsDir + "/join-spec.json"

// resetTestKeptFiles 是 reset 必须保留的文件（含内容）：跑完要逐字节还在。
//
// 其中 /etc/kubernetes/manifests/nginx-proxy.yml 是"kubeadm reset 会删、我们必须写回"的那类
// 清单；其余是压根不该被碰到的配置。
var resetTestKeptFiles = map[string]string{
	"/etc/kubernetes/kubelet.env":               "KUBELET_ARGS=--config=/etc/kubernetes/kubelet-config.yaml\n",
	"/etc/kubernetes/kubelet-config.yaml":       "kind: KubeletConfiguration\ncgroupDriver: systemd\n",
	"/etc/kubernetes/manifests/nginx-proxy.yml": "spec:\n  containers:\n  - image: nginx:1.25\n",
	"/etc/nginx/nginx.conf":                     "events {}\nhttp {}\n",
	"/etc/containerd/config.toml":               "version = 2\n[plugins]\n",
	resetTestToolsDir + "/logs/join.log":        "kubeadm join ok\n",
}

// resetDirtyTree 造一台"有完整集群身份 + 运行时残留"的节点，命令表齐全
// （systemctl 报 active、kubeadm 存在）。
func resetDirtyTree(t *testing.T) (n *verifyCallNode, deps Deps) {
	t.Helper()
	n = newVerifyCallNode(t)
	n.hasPath("systemctl", "/usr/bin/systemctl")
	n.hasPath("kubeadm", "/usr/bin/kubeadm")
	n.cmd("systemctl is-active kubelet", "active\n")
	n.cmd("systemctl stop kubelet", "")
	n.cmd("kubeadm reset -f --cri-socket "+resetCRISocket, "reset done\n")

	deps = Deps{Node: n.node(), Host: "192.0.2.31", ToolsDir: resetTestToolsDir}
	resetWriteIdentityFiles(t, n)
	resetWriteRuntimeFiles(t, n)
	for path, content := range resetTestKeptFiles {
		n.write(path, content)
	}
	// 明文 join 凭据（cutover 在窗口里写下的那一份）。
	if err := writeJoinSpec(deps, specFixture()); err != nil {
		t.Fatalf("create join credential failed: %v", err)
	}
	return n, deps
}

// resetWriteIdentityFiles 写 cutover/purge 那套身份文件。
func resetWriteIdentityFiles(t *testing.T, n *verifyCallNode) {
	t.Helper()
	for _, path := range []string{
		resetKubeletConfPath,
		resetBootstrapConfPath,
		resetCACertPath,
		filepath.Join(resetEtcKubernetes, "kubeadm-client.conf"),
		filepath.Join(resetVarLibKubelet, "config.yaml"),
		filepath.Join(resetVarLibKubelet, "kubeadm-flags.env"),
		filepath.Join(resetPKIDir, "kubelet-client-current.pem"),
	} {
		n.write(path, "x\n")
	}
}

// resetWriteRuntimeFiles 写 CNI / var-lib-kubelet / 其他 kubeconfig 的残留。
func resetWriteRuntimeFiles(t *testing.T, n *verifyCallNode) {
	t.Helper()
	n.write("/etc/kubernetes/admin.conf", "apiVersion: v1\n")
	n.write("/etc/cni/net.d/10-cilium.conf", `{"cniVersion":"0.3.1"}`+"\n")
	n.write("/var/lib/cni/networks/cilium_host", "10.0.0.1\n")
	n.write("/var/lib/kubelet/device-plugins/kubelet.sock", "")
}

// resetFullRunRemoved 是"全部目标 + 干净收尾"应有的 Removed，顺序即执行顺序。
//
// 写死整份清单（而不是 Contains 几条关键路径）：Removed 是给人比对两次运行的结论，
// 多一条、少一条、顺序变了都属于回归。
func resetFullRunRemoved() []string {
	return []string{
		resetTestJoinSpecPath,
		resetKubeletConfPath,
		resetBootstrapConfPath,
		resetCACertPath,
		filepath.Join(resetVarLibKubelet, "config.yaml"),
		filepath.Join(resetVarLibKubelet, "kubeadm-flags.env"),
		filepath.Join(resetEtcKubernetes, "kubeadm-client.conf"),
		filepath.Join(resetPKIDir, "kubelet-client-current.pem"),
		filepath.Join(resetVarLibKubelet, "device-plugins"),
		resetPKIDir,
		filepath.Join(resetCNIConfDir, "10-cilium.conf"),
		filepath.Join(resetVarLibCNI, "networks"),
		filepath.Join(resetEtcKubernetes, "admin.conf"),
	}
}

// TestResetAllTargetsRemovesIdentityAndKeepsPreservedFiles 是 reset 的主用例：
// Targets 为空 → 清全部身份，Removed 覆盖关键路径，Remaining 为空，保留清单原样还在。
func TestResetAllTargetsRemovesIdentityAndKeepsPreservedFiles(t *testing.T) {
	n, deps := resetDirtyTree(t)

	res, err := Reset(context.Background(), deps, contract.ResetArgs{})
	if err != nil {
		t.Fatalf("reset should not fail: %v", err)
	}
	resetAssertStrings(t, "Removed", res.Removed, resetFullRunRemoved())
	resetAssertStrings(t, "Remaining", res.Remaining, nil)

	// 关键路径逐条确认真的不在了（Removed 是"观察"，这里再观察一次落盘状态）。
	env := n.node()
	for _, path := range resetFullRunRemoved() {
		if env.FileExists(path) || env.DirExists(path) {
			t.Fatalf("Removed reports the path deleted, but %s still exists", path)
		}
	}
	// 保留清单逐字节未变。
	for path, want := range resetTestKeptFiles {
		got, ok := env.ReadFile(path)
		if !ok {
			t.Fatalf("%s on the keep list was deleted", path)
		}
		if string(got) != want {
			t.Fatalf("content of %s on the keep list changed:\n got=%q\nwant=%q", path, got, want)
		}
	}
	// ToolsDir 本身（工作目录）必须还在。
	if !env.DirExists(resetTestToolsDir) {
		t.Fatalf("reset must not delete the work directory %s", resetTestToolsDir)
	}
	// kubeadm 存在 → 必须真的跑了 kubeadm reset；kubelet 必须先停。
	if calls := n.callsContaining("kubeadm reset -f"); len(calls) != 1 {
		t.Fatalf("with kubeadm in PATH, kubeadm reset must run once, got: %v", calls)
	}
	if calls := n.callsContaining("systemctl stop kubelet"); len(calls) == 0 {
		t.Fatalf("kubelet is running and must be stopped first, command table: %v", n.calls)
	}
}

// TestResetUnknownTargetIsRejected 钉住"未知目标名不静默忽略"。
func TestResetUnknownTargetIsRejected(t *testing.T) {
	_, deps := resetDirtyTree(t)

	_, err := Reset(context.Background(), deps, contract.ResetArgs{Targets: []string{"no-such-target"}})
	if err == nil {
		t.Fatal("unknown target name must error")
	}
	if !strings.Contains(err.Error(), "no-such-target") {
		t.Fatalf("error must name the wrong target, got: %v", err)
	}
	if !strings.Contains(err.Error(), resetTargetKubeletIdentity) {
		t.Fatalf("error must list the valid target names, got: %v", err)
	}
}

// TestResetOnlyRequestedTargets 钉住"Targets 非空 = 只清列出的目标"。
func TestResetOnlyRequestedTargets(t *testing.T) {
	n, deps := resetDirtyTree(t)

	res, err := Reset(context.Background(), deps, contract.ResetArgs{Targets: []string{resetTargetCNI}})
	if err != nil {
		t.Fatalf("cleaning only cni should not fail: %v", err)
	}
	resetAssertStrings(t, "Removed", res.Removed, []string{
		filepath.Join(resetCNIConfDir, "10-cilium.conf"),
		filepath.Join(resetVarLibCNI, "networks"),
	})
	resetAssertStrings(t, "Remaining", res.Remaining, nil)

	env := n.node()
	for _, path := range []string{resetKubeletConfPath, resetTestJoinSpecPath, resetCACertPath} {
		if !env.FileExists(path) {
			t.Fatalf("only cni was selected; %s must not be deleted", path)
		}
	}
	// 没选 kubelet-identity / var-lib-kubelet 就不该停 kubelet（少动一样是一样）。
	if calls := n.callsContaining("systemctl stop"); len(calls) != 0 {
		t.Fatalf("cleaning only cni must not stop kubelet, got: %v", calls)
	}
}

// TestResetIsIdempotentAcrossTwoRuns 钉住"重试同一台机器得到可比的结论"：
// 第二次 Removed 为空，Remaining 与第一次一致。
func TestResetIsIdempotentAcrossTwoRuns(t *testing.T) {
	_, deps := resetDirtyTree(t)

	first, err := Reset(context.Background(), deps, contract.ResetArgs{})
	if err != nil {
		t.Fatalf("first reset failed: %v", err)
	}
	second, err := Reset(context.Background(), deps, contract.ResetArgs{})
	if err != nil {
		t.Fatalf("second reset should not fail (if already clean, return directly): %v", err)
	}
	if len(second.Removed) != 0 {
		t.Fatalf("second reset must not delete anything, got: %v", second.Removed)
	}
	resetAssertStrings(t, "Remaining (second run)", second.Remaining, first.Remaining)
}

// TestResetWithoutKubeadmReportsResidueInRemaining 钉住"kubeadm 缺失必须可见"。
//
// 旧实现是 `if have kubeadm; then …`，没有 kubeadm 时静默跳过、接口上什么也看不见。
// 现在的做法：kubeadm 自己的残留（plugins_registry）不手工删，于是它出现在 Remaining 里；
// 身份文件照样删干净，节点不会因为缺一个工具就停在半路。
func TestResetWithoutKubeadmReportsResidueInRemaining(t *testing.T) {
	n, deps := resetDirtyTree(t)
	delete(n.paths, "kubeadm")
	n.write("/var/lib/kubelet/plugins_registry/kubelet.sock", "")
	deps.Node = n.node()

	first, err := Reset(context.Background(), deps, contract.ResetArgs{})
	if err != nil {
		t.Fatalf("missing kubeadm should not make reset fail: %v", err)
	}
	if calls := n.callsContaining("kubeadm"); len(calls) != 0 {
		t.Fatalf("kubeadm must not be called when it is absent, got: %v", calls)
	}
	resetAssertStrings(t, "Remaining", first.Remaining,
		[]string{filepath.Join(resetVarLibKubelet, "plugins_registry")})
	if !resetContains(first.Removed, resetKubeletConfPath) {
		t.Fatalf("identity files must still be deleted without kubeadm, Removed: %v", first.Removed)
	}
	if !resetContains(first.Removed, resetTestJoinSpecPath) {
		t.Fatalf("join credential must be deleted, Removed: %v", first.Removed)
	}
	if resetContains(first.Removed, filepath.Join(resetVarLibKubelet, "plugins_registry")) {
		t.Fatalf("plugins_registry belongs to kubeadm and must not be deleted manually by reset: %v", first.Removed)
	}

	// 重试一次：Removed 为空，Remaining 一致（这就是"可比"的含义）。
	second, err := Reset(context.Background(), deps, contract.ResetArgs{})
	if err != nil {
		t.Fatalf("second reset failed: %v", err)
	}
	if len(second.Removed) != 0 {
		t.Fatalf("second reset must not delete anything, got: %v", second.Removed)
	}
	resetAssertStrings(t, "Remaining (second run)", second.Remaining, first.Remaining)
}

// TestResetKubeadmFailureStopsWithState 钉住"不要吞错误"：
// kubeadm reset 失败要说清停在哪一步、节点现在什么状态，并且不带半截结论。
func TestResetKubeadmFailureStopsWithState(t *testing.T) {
	n, deps := resetDirtyTree(t)
	// kubeadm 在 PATH（HasCommand 走 LookPath），但命令表里没登记 → Run 报"命令失败"。
	delete(n.cmds, "kubeadm reset -f --cri-socket "+resetCRISocket)
	deps.Node = n.node()

	res, err := Reset(context.Background(), deps, contract.ResetArgs{})
	if err == nil {
		t.Fatal("kubeadm reset failure must be reported, not swallowed")
	}
	for _, want := range []string{"kubeadm reset", "kubelet stopped", "identity files not yet deleted", resetTestJoinSpecPath} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error message is missing %q (it must show which step it stopped at, the node state, and what was already deleted):\n%v", want, err)
		}
	}
	if len(res.Removed) != 0 || len(res.Remaining) != 0 {
		t.Fatalf("a failure must not carry a conclusion (contract: non-empty Error means no result): %+v", res)
	}
	// 停在 kubeadm 那一步 → 身份文件还没删。
	if !n.node().FileExists(resetKubeletConfPath) {
		t.Fatal("the failure happened before identity files were deleted; kubelet.conf must not already be removed")
	}
}

// TestResetRefusesToDeletePreservedPaths 是保留清单的哨兵测试：算错路径时必须是错误，
// 而不是一次误删。
func TestResetRefusesToDeletePreservedPaths(t *testing.T) {
	n, _ := resetDirtyTree(t)
	deps := Deps{Node: n.node(), Host: "192.0.2.31", ToolsDir: resetTestToolsDir}

	cases := []struct {
		name     string
		path     string
		contains string
	}{
		{"kubelet.env", resetKubeletEnvPath, "keep list"},
		{"kubelet-config.yaml", resetKubeletConfigPath, "keep list"},
		{"manifest in manifests", filepath.Join(resetManifestsDir, "nginx-proxy.yml"), "keep list"},
		{"nginx.conf", resetNginxConfPath, "keep list"},
		{"containerd config", resetContainerdConfPath, "keep list"},
		{"outside allowed prefixes", "/etc/passwd", "reset may clean"},
		{"relative path", "join-spec.json", "absolute paths"},
	}
	for _, tc := range cases {
		err := resetCheckRemovable(deps, tc.path)
		if err == nil {
			t.Fatalf("%s: %s must be rejected", tc.name, tc.path)
		}
		if !strings.Contains(err.Error(), tc.contains) {
			t.Fatalf("%s: error must state the reason (containing %q), got: %v", tc.name, tc.contains, err)
		}
	}
	if err := resetCheckRemovable(deps, filepath.Join(resetPKIDir, "kubelet-client-current.pem")); err != nil {
		t.Fatalf("identity files should be allowed to be deleted: %v", err)
	}
	if err := resetCheckRemovable(deps, resetTestJoinSpecPath); err != nil {
		t.Fatalf("join credential under ToolsDir should be allowed to be deleted: %v", err)
	}
}

// TestResetRestoresManifestsAfterKubeadm 钉住"manifests 里的非 .conf 清单必须保留"：
// kubeadm reset 在控制面节点上会把静态 Pod 清单删掉，所以跑之前快照、跑完写回。
func TestResetRestoresManifestsAfterKubeadm(t *testing.T) {
	n, _ := resetDirtyTree(t)
	deps := Deps{Node: n.node(), Host: "192.0.2.31", ToolsDir: resetTestToolsDir}
	kept := filepath.Join(resetManifestsDir, "kube-apiserver.yaml")
	n.write(kept, "kind: Pod\n")
	n.write(filepath.Join(resetManifestsDir, "not-a-manifest.conf"), "keep: no\n")

	snapshot := resetSnapshotManifests(deps)
	if len(snapshot) != 2 {
		t.Fatalf("snapshot should contain the two non-.conf manifests nginx-proxy.yml and kube-apiserver.yaml, got: %+v", snapshot)
	}
	for _, f := range snapshot {
		if strings.HasSuffix(f.path, ".conf") {
			t.Fatalf(".conf is not on the keep list and must not be in the snapshot: %+v", f)
		}
	}

	// 模拟 kubeadm reset 删掉清单。
	if err := os.Remove(deps.Node.Path(kept)); err != nil {
		t.Fatalf("simulated manifest deletion failed: %v", err)
	}
	restored, err := resetRestoreManifests(deps, snapshot)
	if err != nil {
		t.Fatalf("restoring manifest failed: %v", err)
	}
	resetAssertStrings(t, "restored", restored, []string{kept})
	data, ok := n.node().ReadFile(kept)
	if !ok || string(data) != "kind: Pod\n" {
		t.Fatalf("content after restore is wrong: ok=%v data=%q", ok, data)
	}
	st, err := os.Stat(deps.Node.Path(kept))
	if err != nil {
		t.Fatalf("restored file should exist: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o644 {
		t.Fatalf("restore must write back the original permission bits (fixture is 0644), got %o", perm)
	}
}

// TestResetKubeConfSkipsDirectoriesAndReportsThem 钉住 Remaining 的语义：
// 它是"收尾后仍然存在的路径"，而不是"没选的目标"。通配符匹配到目录时不递归删，
// 于是那个目录会出现在 Remaining 里被看见。
func TestResetKubeConfSkipsDirectoriesAndReportsThem(t *testing.T) {
	n, deps := resetDirtyTree(t)
	dirNamedConf := filepath.Join(resetEtcKubernetes, "weird.conf")
	if err := os.MkdirAll(deps.Node.Path(dirNamedConf), 0o755); err != nil {
		t.Fatalf("create directory failed: %v", err)
	}
	deps.Node = n.node()

	res, err := Reset(context.Background(), deps, contract.ResetArgs{Targets: []string{resetTargetKubeConf}})
	if err != nil {
		t.Fatalf("reset failed: %v", err)
	}
	if !resetContains(res.Removed, filepath.Join(resetEtcKubernetes, "admin.conf")) {
		t.Fatalf("admin.conf should be deleted, got: %v", res.Removed)
	}
	resetAssertStrings(t, "Remaining", res.Remaining, []string{dirNamedConf})
}

// TestResetRemovesKubeletConfBackup 验证 join 改写 server 时留下的 kubelet.conf.bak-*
// 凭据备份在默认全清及指定 kubelet-identity 目标下都会被删除并计入 Removed，收尾 Remaining 中不残留。
func TestResetRemovesKubeletConfBackup(t *testing.T) {
	backupPath := filepath.Join(resetEtcKubernetes, "kubelet.conf.bak-1700000000")

	cases := []struct {
		name    string
		targets []string
	}{
		{"all targets (default)", nil},
		{"kubelet-identity target", []string{resetTargetKubeletIdentity}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, deps := resetDirtyTree(t)
			n.write(backupPath, "apiVersion: v1\nkind: Config\nserver: https://192.0.2.99:6443\n")
			deps.Node = n.node()

			res, err := Reset(context.Background(), deps, contract.ResetArgs{Targets: tc.targets})
			if err != nil {
				t.Fatalf("reset should not fail: %v", err)
			}
			if !resetContains(res.Removed, backupPath) {
				t.Fatalf("Removed should include %s, got: %v", backupPath, res.Removed)
			}
			if resetContains(res.Remaining, backupPath) {
				t.Fatalf("Remaining must not include %s, got: %v", backupPath, res.Remaining)
			}
			resetAssertStrings(t, "Remaining", res.Remaining, nil)
			if n.node().FileExists(backupPath) {
				t.Fatalf("%s should be deleted from disk", backupPath)
			}

			// 重跑幂等：不再重复计入 Removed，也不残留于 Remaining。
			second, err := Reset(context.Background(), deps, contract.ResetArgs{Targets: tc.targets})
			if err != nil {
				t.Fatalf("second reset should not fail: %v", err)
			}
			resetAssertStrings(t, "Removed (second run)", second.Removed, nil)
			resetAssertStrings(t, "Remaining (second run)", second.Remaining, nil)
		})
	}

	t.Run("only kubelet.conf.bak-* left", func(t *testing.T) {
		n := newVerifyCallNode(t)
		n.hasPath("systemctl", "/usr/bin/systemctl")
		n.hasPath("kubeadm", "/usr/bin/kubeadm")
		n.cmd("systemctl is-active kubelet", "inactive\n")
		n.cmd("kubeadm reset -f --cri-socket "+resetCRISocket, "reset done\n")
		n.write(backupPath, "apiVersion: v1\nkind: Config\nserver: https://192.0.2.99:6443\n")
		deps := Deps{Node: n.node(), Host: "192.0.2.31", ToolsDir: resetTestToolsDir}

		res, err := Reset(context.Background(), deps, contract.ResetArgs{Targets: []string{resetTargetKubeletIdentity}})
		if err != nil {
			t.Fatalf("reset should not fail: %v", err)
		}
		resetAssertStrings(t, "Removed", res.Removed, []string{backupPath})
		resetAssertStrings(t, "Remaining", res.Remaining, nil)
		if n.node().FileExists(backupPath) {
			t.Fatalf("%s should be deleted from disk", backupPath)
		}
	})
}

// resetAssertStrings 比对整份字符串列表（nil 与空切片都要分清：本动作的契约就是"空 = 没有"）。
func resetAssertStrings(t *testing.T, label string, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s wrong:\n got=%#v\nwant=%#v", label, got, want)
	}
}

// resetContains 判列表里有没有某一项。
func resetContains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
