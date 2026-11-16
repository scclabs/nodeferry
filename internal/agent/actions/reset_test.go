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
		t.Fatalf("造 join 凭据失败: %v", err)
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
		t.Fatalf("reset 不该失败: %v", err)
	}
	resetAssertStrings(t, "Removed", res.Removed, resetFullRunRemoved())
	resetAssertStrings(t, "Remaining", res.Remaining, nil)

	// 关键路径逐条确认真的不在了（Removed 是"观察"，这里再观察一次落盘状态）。
	env := n.node()
	for _, path := range resetFullRunRemoved() {
		if env.FileExists(path) || env.DirExists(path) {
			t.Fatalf("Removed 里报告已删除，但 %s 还在", path)
		}
	}
	// 保留清单逐字节未变。
	for path, want := range resetTestKeptFiles {
		got, ok := env.ReadFile(path)
		if !ok {
			t.Fatalf("保留清单里的 %s 被删了", path)
		}
		if string(got) != want {
			t.Fatalf("保留清单里的 %s 内容变了:\n got=%q\nwant=%q", path, got, want)
		}
	}
	// ToolsDir 本身（工作目录）必须还在。
	if !env.DirExists(resetTestToolsDir) {
		t.Fatalf("reset 不该删掉工作目录 %s", resetTestToolsDir)
	}
	// kubeadm 存在 → 必须真的跑了 kubeadm reset；kubelet 必须先停。
	if calls := n.callsContaining("kubeadm reset -f"); len(calls) != 1 {
		t.Fatalf("kubeadm 在 PATH 时必须跑一次 kubeadm reset，实际: %v", calls)
	}
	if calls := n.callsContaining("systemctl stop kubelet"); len(calls) == 0 {
		t.Fatalf("kubelet 在跑时必须先停它，实际命令表: %v", n.calls)
	}
}

// TestResetUnknownTargetIsRejected 钉住"未知目标名不静默忽略"。
func TestResetUnknownTargetIsRejected(t *testing.T) {
	_, deps := resetDirtyTree(t)

	_, err := Reset(context.Background(), deps, contract.ResetArgs{Targets: []string{"no-such-target"}})
	if err == nil {
		t.Fatal("未知目标名必须报错")
	}
	if !strings.Contains(err.Error(), "no-such-target") {
		t.Fatalf("错误要点名写错的目标，实际: %v", err)
	}
	if !strings.Contains(err.Error(), resetTargetKubeletIdentity) {
		t.Fatalf("错误要列出可用目标名，实际: %v", err)
	}
}

// TestResetOnlyRequestedTargets 钉住"Targets 非空 = 只清列出的目标"。
func TestResetOnlyRequestedTargets(t *testing.T) {
	n, deps := resetDirtyTree(t)

	res, err := Reset(context.Background(), deps, contract.ResetArgs{Targets: []string{resetTargetCNI}})
	if err != nil {
		t.Fatalf("只清 cni 不该失败: %v", err)
	}
	resetAssertStrings(t, "Removed", res.Removed, []string{
		filepath.Join(resetCNIConfDir, "10-cilium.conf"),
		filepath.Join(resetVarLibCNI, "networks"),
	})
	resetAssertStrings(t, "Remaining", res.Remaining, nil)

	env := n.node()
	for _, path := range []string{resetKubeletConfPath, resetTestJoinSpecPath, resetCACertPath} {
		if !env.FileExists(path) {
			t.Fatalf("只选了 cni，%s 不该被删", path)
		}
	}
	// 没选 kubelet-identity / var-lib-kubelet 就不该停 kubelet（少动一样是一样）。
	if calls := n.callsContaining("systemctl stop"); len(calls) != 0 {
		t.Fatalf("只清 cni 时不该停 kubelet，实际: %v", calls)
	}
}

// TestResetIsIdempotentAcrossTwoRuns 钉住"重试同一台机器得到可比的结论"：
// 第二次 Removed 为空，Remaining 与第一次一致。
func TestResetIsIdempotentAcrossTwoRuns(t *testing.T) {
	_, deps := resetDirtyTree(t)

	first, err := Reset(context.Background(), deps, contract.ResetArgs{})
	if err != nil {
		t.Fatalf("第一次 reset 失败: %v", err)
	}
	second, err := Reset(context.Background(), deps, contract.ResetArgs{})
	if err != nil {
		t.Fatalf("第二次 reset 不该失败（已是干净的则直接返回）: %v", err)
	}
	if len(second.Removed) != 0 {
		t.Fatalf("第二次不该再删任何东西，实际: %v", second.Removed)
	}
	resetAssertStrings(t, "Remaining（第二次）", second.Remaining, first.Remaining)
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
		t.Fatalf("缺 kubeadm 不该让 reset 失败: %v", err)
	}
	if calls := n.callsContaining("kubeadm"); len(calls) != 0 {
		t.Fatalf("没有 kubeadm 时不该调用它，实际: %v", calls)
	}
	resetAssertStrings(t, "Remaining", first.Remaining,
		[]string{filepath.Join(resetVarLibKubelet, "plugins_registry")})
	if !resetContains(first.Removed, resetKubeletConfPath) {
		t.Fatalf("没有 kubeadm 时身份文件仍必须删掉，实际 Removed: %v", first.Removed)
	}
	if !resetContains(first.Removed, resetTestJoinSpecPath) {
		t.Fatalf("join 凭据必须删掉，实际 Removed: %v", first.Removed)
	}
	if resetContains(first.Removed, filepath.Join(resetVarLibKubelet, "plugins_registry")) {
		t.Fatalf("plugins_registry 是 kubeadm 的领地，不该由 reset 手工删: %v", first.Removed)
	}

	// 重试一次：Removed 为空，Remaining 一致（这就是"可比"的含义）。
	second, err := Reset(context.Background(), deps, contract.ResetArgs{})
	if err != nil {
		t.Fatalf("第二次 reset 失败: %v", err)
	}
	if len(second.Removed) != 0 {
		t.Fatalf("第二次不该再删任何东西，实际: %v", second.Removed)
	}
	resetAssertStrings(t, "Remaining（第二次）", second.Remaining, first.Remaining)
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
		t.Fatal("kubeadm reset 失败必须报错，不能吞掉")
	}
	for _, want := range []string{"kubeadm reset", "kubelet stopped", "identity files not yet deleted", resetTestJoinSpecPath} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误信息里缺少 %q（要能看出停在哪一步、节点什么状态、已删了什么）:\n%v", want, err)
		}
	}
	if len(res.Removed) != 0 || len(res.Remaining) != 0 {
		t.Fatalf("失败时不该带结论（契约：Error 非空则不带结果）: %+v", res)
	}
	// 停在 kubeadm 那一步 → 身份文件还没删。
	if !n.node().FileExists(resetKubeletConfPath) {
		t.Fatal("失败发生在删身份文件之前，kubelet.conf 不该已经被删")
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
		{"manifests 里的清单", filepath.Join(resetManifestsDir, "nginx-proxy.yml"), "keep list"},
		{"nginx.conf", resetNginxConfPath, "keep list"},
		{"containerd 配置", resetContainerdConfPath, "keep list"},
		{"不在允许前缀内", "/etc/passwd", "reset may clean"},
		{"相对路径", "join-spec.json", "absolute paths"},
	}
	for _, tc := range cases {
		err := resetCheckRemovable(deps, tc.path)
		if err == nil {
			t.Fatalf("%s：%s 必须被拒绝", tc.name, tc.path)
		}
		if !strings.Contains(err.Error(), tc.contains) {
			t.Fatalf("%s：错误信息要说明原因（含 %q），实际: %v", tc.name, tc.contains, err)
		}
	}
	if err := resetCheckRemovable(deps, filepath.Join(resetPKIDir, "kubelet-client-current.pem")); err != nil {
		t.Fatalf("身份文件应当允许删: %v", err)
	}
	if err := resetCheckRemovable(deps, resetTestJoinSpecPath); err != nil {
		t.Fatalf("ToolsDir 下的 join 凭据应当允许删: %v", err)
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
		t.Fatalf("快照应包含 nginx-proxy.yml 与 kube-apiserver.yaml 两个非 .conf 清单，实际: %+v", snapshot)
	}
	for _, f := range snapshot {
		if strings.HasSuffix(f.path, ".conf") {
			t.Fatalf(".conf 不在保留清单里，不该进快照: %+v", f)
		}
	}

	// 模拟 kubeadm reset 删掉清单。
	if err := os.Remove(deps.Node.Path(kept)); err != nil {
		t.Fatalf("模拟删除清单失败: %v", err)
	}
	restored, err := resetRestoreManifests(deps, snapshot)
	if err != nil {
		t.Fatalf("还原清单失败: %v", err)
	}
	resetAssertStrings(t, "restored", restored, []string{kept})
	data, ok := n.node().ReadFile(kept)
	if !ok || string(data) != "kind: Pod\n" {
		t.Fatalf("还原后的内容不对: ok=%v data=%q", ok, data)
	}
	st, err := os.Stat(deps.Node.Path(kept))
	if err != nil {
		t.Fatalf("还原后的文件应存在: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o644 {
		t.Fatalf("还原要按原权限位写回（造现场是 0644），实际 %o", perm)
	}
}

// TestResetKubeConfSkipsDirectoriesAndReportsThem 钉住 Remaining 的语义：
// 它是"收尾后仍然存在的路径"，而不是"没选的目标"。通配符匹配到目录时不递归删，
// 于是那个目录会出现在 Remaining 里被看见。
func TestResetKubeConfSkipsDirectoriesAndReportsThem(t *testing.T) {
	n, deps := resetDirtyTree(t)
	dirNamedConf := filepath.Join(resetEtcKubernetes, "weird.conf")
	if err := os.MkdirAll(deps.Node.Path(dirNamedConf), 0o755); err != nil {
		t.Fatalf("造目录失败: %v", err)
	}
	deps.Node = n.node()

	res, err := Reset(context.Background(), deps, contract.ResetArgs{Targets: []string{resetTargetKubeConf}})
	if err != nil {
		t.Fatalf("reset 失败: %v", err)
	}
	if !resetContains(res.Removed, filepath.Join(resetEtcKubernetes, "admin.conf")) {
		t.Fatalf("admin.conf 应当被删，实际: %v", res.Removed)
	}
	resetAssertStrings(t, "Remaining", res.Remaining, []string{dirNamedConf})
}

// resetAssertStrings 比对整份字符串列表（nil 与空切片都要分清：本动作的契约就是"空 = 没有"）。
func resetAssertStrings(t *testing.T, label string, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s 不对:\n got=%#v\nwant=%#v", label, got, want)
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
