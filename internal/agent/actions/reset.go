// reset.go —— 白名单第 6 个动作：清理节点身份（破坏性）。
//
// 契约（docs/contracts/contract-actions.md §2.6）：与 cutover 的分界是**出口状态**——
// `cutover` 是"离开旧集群去新的"（带着 JoinSpec，窗口内只能向前），`reset` 是"变干净"
// （不与某个目标集群绑定，例如节点要下线）。所以这里不碰代理指向、不做归属判定、不联网。
//
// Targets 为空 = 按节点本地事实清理**全部身份**（即下面按固定顺序跑完整套预设目标）；
// 非空 = 只清理列出的目标。目标名是稳定契约，未知名字直接报错并列出可用名（不静默忽略）：
//
//	join-credential   本地 join 凭据（ToolsDir/join-spec.json，明文 bootstrap token）
//	kubelet-identity  停 kubelet → kubeadm reset → 删身份文件（kubelet.conf、
//	                  bootstrap-kubelet.conf、kubeadm-client.conf*、/etc/kubernetes/ssl/ca.crt、
//	                  /var/lib/kubelet/pki/*、/var/lib/kubelet/{config.yaml,kubeadm-flags.env}）
//	var-lib-kubelet   /var/lib/kubelet 下的内容（kubeadm 自己的 plugins_registry 除外，见下）
//	cni               /etc/cni/net.d/* 与 /var/lib/cni/*
//	kube-conf         /etc/kubernetes/*.conf
//
// join-credential 排在最前：后面的步骤可能因为节点现状而停下，明文 token 不该成为陪葬。
//
// **必须保留**（有专门的哨兵，误删会直接报错，见 resetCheckRemovable）：
// /etc/kubernetes/kubelet.env、/etc/kubernetes/kubelet-config.yaml、
// /etc/kubernetes/manifests 里的非 .conf 清单（kubeadm reset 在控制面节点上会删它们，
// 所以跑之前先快照、跑完按原内容与原权限位写回）、/etc/nginx/nginx.conf、
// containerd 配置、以及 Deps.ToolsDir（凭据文件本身除外）。
//
// **Removed / Remaining 是收尾后的实际观察**，不是"打算删什么"的抄写：
//   - Removed 是"这一次确实删掉的路径"（删除前存在、删除后不在）；
//   - Remaining 是"目标集合里收尾后仍然存在的路径"。
//
// 这样重试同一台机器得到可比的结论：第二次 Removed 为空（或只剩真正的幂等项），
// Remaining 与第一次一致。也正因为如此，**kubeadm 缺失不会被静默跳过**（旧实现
// `if have kubeadm; then …` 在结论里什么也看不见）：`/var/lib/kubelet/plugins_registry`
// 是 kubeadm 的领地，我们从不手工删它，没有 kubeadm 时它就会留到 Remaining 里；
// kubeadm 在跑但退出非 0 时，直接报错说清停在哪一步、节点现在什么状态。
//
// 本动作不生成任何 shell 脚本、不走 `sh -c`：每一步都是 Go 直接调进程或动文件。
package actions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodeio"
)

// reset 目标名。它们是 ResetArgs.Targets 的取值，属稳定契约，不要随手改。
const (
	resetTargetJoinCredential  = "join-credential"
	resetTargetKubeletIdentity = "kubelet-identity"
	resetTargetVarLibKubelet   = "var-lib-kubelet"
	resetTargetCNI             = "cni"
	resetTargetKubeConf        = "kube-conf"
)

// reset 用到的节点路径（与旧脚本、与 nodefacts 同源）。
const (
	resetEtcKubernetes      = "/etc/kubernetes"
	resetKubeletConfPath    = "/etc/kubernetes/kubelet.conf"
	resetBootstrapConfPath  = "/etc/kubernetes/bootstrap-kubelet.conf"
	resetCACertPath         = "/etc/kubernetes/ssl/ca.crt"
	resetManifestsDir       = "/etc/kubernetes/manifests"
	resetKubeletEnvPath     = "/etc/kubernetes/kubelet.env"
	resetKubeletConfigPath  = "/etc/kubernetes/kubelet-config.yaml"
	resetPKIDir             = "/var/lib/kubelet/pki"
	resetVarLibKubelet      = "/var/lib/kubelet"
	resetCNIConfDir         = "/etc/cni/net.d"
	resetVarLibCNI          = "/var/lib/cni"
	resetNginxConfPath      = "/etc/nginx/nginx.conf"
	resetContainerdConfPath = "/etc/containerd/config.toml"
	resetCRISocket          = "unix:///run/containerd/containerd.sock"

	// resetDetailSnippetMax 是错误信息里附带的原始输出上限：结论要能一眼读到，
	// 整份 kubeadm 输出会把"停在哪一步"淹掉。
	resetDetailSnippetMax = 200
)

// resetTargetOrder 既是预设目标集合，也是执行顺序（也是"可用目标名"的展示顺序）。
var resetTargetOrder = []string{
	resetTargetJoinCredential,
	resetTargetKubeletIdentity,
	resetTargetVarLibKubelet,
	resetTargetCNI,
	resetTargetKubeConf,
}

// resetKeepPaths 是 reset **绝不允许删**的具体文件（"必须保留"清单的落地）。
// 这不是文档，是哨兵：一旦某条路径计算写错，这里会把误删变成一条错误，而不是一次事故。
var resetKeepPaths = []string{
	resetKubeletEnvPath,
	resetKubeletConfigPath,
	resetNginxConfPath,
	resetContainerdConfPath,
}

// resetKeepPrefixes 是 reset 绝不允许递归进入的目录树。
var resetKeepPrefixes = []string{
	resetManifestsDir,
	"/etc/containerd",
	"/etc/nginx",
	"/etc/systemd",
	"/etc/modules-load.d",
	"/etc/sysctl.d",
}

// resetAllowedPrefixes 是 reset 允许清理的前缀（Deps.ToolsDir 在检查时追加）。
// 单独列出而不是"除了保留清单都能删"：默认放行的清理动作会删掉不该删的东西。
var resetAllowedPrefixes = []string{
	resetEtcKubernetes,
	resetVarLibKubelet,
	resetCNIConfDir,
	resetVarLibCNI,
}

// resetKubeadmOwnedPaths 是"由 kubeadm reset 负责清、我们不手工删"的路径。
//
// 它们是运行时残留（设备插件 socket），不含身份与凭据，手工删也没有技术障碍。留给 kubeadm
// 有一个实打实的好处：**没装 kubeadm 时它会留在 Remaining 里**，"kubeadm reset 没跑"这件事
// 因此在结论里可见，而不是像旧实现那样静默跳过。
var resetKubeadmOwnedPaths = []string{"/var/lib/kubelet/plugins_registry"}

// resetTargetSpec 描述一个目标：怎么清、清完还剩什么。
type resetTargetSpec struct {
	// remove 执行清理，返回"这一次确实删掉的路径"。
	remove func(ctx context.Context, d Deps) ([]string, error)
	// remaining 返回收尾后该目标域内仍然存在的路径（实际观察，不假设）。
	remaining func(d Deps) []string
}

// resetTargets 是目标名 → 实现。map 而不是 switch：加目标时只多一行，不会漏掉 Remaining。
var resetTargets = map[string]resetTargetSpec{
	resetTargetJoinCredential:  {remove: resetRemoveJoinCredential, remaining: resetRemainingJoinCredential},
	resetTargetKubeletIdentity: {remove: resetRemoveKubeletIdentity, remaining: resetRemainingKubeletIdentity},
	resetTargetVarLibKubelet:   {remove: resetRemoveVarLibKubelet, remaining: resetRemainingVarLibKubelet},
	resetTargetCNI:             {remove: resetRemoveCNI, remaining: resetRemainingCNI},
	resetTargetKubeConf:        {remove: resetRemoveKubeConf, remaining: resetRemainingKubeConf},
}

// Reset 清理节点上的集群身份（白名单第 6 个动作）。
func Reset(ctx context.Context, d Deps, args contract.ResetArgs) (contract.ResetResult, error) {
	if d.Node == nil {
		return contract.ResetResult{}, fmt.Errorf("reset has no node environment (Deps.Node is empty), cannot clean up")
	}
	targets, err := resetSelectTargets(args.Targets)
	if err != nil {
		return contract.ResetResult{}, err
	}

	var removed []string
	seenRemoved := map[string]bool{}
	for _, name := range targets {
		got, err := resetTargets[name].remove(ctx, d)
		if err != nil {
			// 已经生效的删除不回滚（删除本身不该被"半途失败"变成未定义状态），
			// 所以错误里要带上"本次已删除"，让人知道节点现在处于什么状态。
			return contract.ResetResult{}, fmt.Errorf(
				"reset stopped at target %q (node not rolled back; already removed: %s): %w", name, orNone(removed), err)
		}
		for _, p := range got {
			if !seenRemoved[p] {
				seenRemoved[p] = true
				removed = append(removed, p)
			}
		}
	}

	// Remaining 在全部清理之后重走一遍观察：它是"收尾后节点上真实还在什么"，
	// 而不是"哪些目标没选"。
	var remaining []string
	seenRemaining := map[string]bool{}
	for _, name := range targets {
		for _, p := range resetTargets[name].remaining(d) {
			if !seenRemaining[p] {
				seenRemaining[p] = true
				remaining = append(remaining, p)
			}
		}
	}
	return contract.ResetResult{Removed: removed, Remaining: remaining}, nil
}

// resetSelectTargets 把请求的目标名解析成执行列表；空 = 全部（按预设顺序）。
//
// 未知名字必须报错并列出可用名：静默忽略一个写错的 target，等于让人以为清理过了。
// 去重后按预设顺序执行，保证同一份请求得到同一份 Removed/Remaining 顺序。
func resetSelectTargets(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return append([]string(nil), resetTargetOrder...), nil
	}
	want := map[string]bool{}
	for _, raw := range requested {
		name := strings.TrimSpace(raw)
		if _, ok := resetTargets[name]; !ok {
			return nil, fmt.Errorf("unknown reset target %q; available targets: %s",
				raw, strings.Join(resetTargetOrder, ", "))
		}
		want[name] = true
	}
	out := make([]string, 0, len(want))
	for _, name := range resetTargetOrder {
		if want[name] {
			out = append(out, name)
		}
	}
	return out, nil
}

// ---- join-credential ----

// resetRemoveJoinCredential 删本地 join 凭据（明文 bootstrap token，reset = 变干净）。
func resetRemoveJoinCredential(_ context.Context, d Deps) ([]string, error) {
	path := joinSpecPath(d)
	if err := resetCheckRemovable(d, path); err != nil {
		return nil, err
	}
	existed := d.Node.FileExists(path)
	if err := removeJoinSpec(d); err != nil {
		return nil, err
	}
	if !existed {
		return nil, nil
	}
	return []string{path}, nil
}

func resetRemainingJoinCredential(d Deps) []string {
	path := joinSpecPath(d)
	if d.Node.FileExists(path) {
		return []string{path}
	}
	return nil
}

// ---- kubelet-identity ----

// resetRemoveKubeletIdentity 停 kubelet → kubeadm reset → 删身份文件。
//
// 顺序不能换：kubelet 还在跑时删掉的 kubelet.conf 会被它自己写回来（旧脚本的注释也是这么说的）。
func resetRemoveKubeletIdentity(ctx context.Context, d Deps) ([]string, error) {
	present := resetIdentityPresent(d)
	if len(present) == 0 {
		// 已经干净：连 kubelet 都不用停。本动作要幂等，重跑不该有副作用。
		return nil, nil
	}

	state, err := resetStopKubelet(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("stopped at the \"stop kubelet\" step (no identity file deleted yet, node still has %s): %w",
			orNone(present), err)
	}

	// kubeadm reset 在控制面节点上会顺手删掉 /etc/kubernetes/manifests 里的静态 Pod 清单，
	// 而那些清单（nginx-proxy.yml 等非 .conf 文件）在"必须保留"清单里：先快照，跑完写回。
	snapshot := resetSnapshotManifests(d)
	if d.Node.HasCommand("kubeadm") {
		// RunCapture：kubeadm 的诊断在 stderr，而下面那句错误信息要靠它才有内容。
		out, err := d.Node.RunCapture(ctx, "kubeadm", "reset", "-f", "--cri-socket", resetCRISocket)
		if err != nil {
			return nil, fmt.Errorf(
				"stopped at the \"kubeadm reset\" step (%s; identity files not yet deleted, kubeadm may have removed some): %w (kubeadm output: %s)",
				state, err, snippet(out, resetDetailSnippetMax))
		}
	}
	// kubeadm 不在 PATH：见文件头的说明——kubeadm 自己的残留不手工删，于是会出现在 Remaining 里。
	if _, err := resetRestoreManifests(d, snapshot); err != nil {
		return nil, fmt.Errorf("stopped at the \"restore static Pod manifests\" step (kubeadm reset already finished, identity files not yet deleted): %w", err)
	}
	return resetRemoveIdentityFiles(d)
}

// resetIdentityExactPaths 是 cutover/purge 同款的身份文件（精确路径）。
func resetIdentityExactPaths() []string {
	return []string{
		resetKubeletConfPath,
		resetBootstrapConfPath,
		resetCACertPath,
		filepath.Join(resetVarLibKubelet, "config.yaml"),
		filepath.Join(resetVarLibKubelet, "kubeadm-flags.env"),
	}
}

// resetIdentityGlobs 是备份/临时形态的身份文件（旧脚本 purge_identity 里那一串通配符，
// 外加 join 改写 server 时留下的 kubelet.conf.bak-*）。
func resetIdentityGlobs() []string {
	return []string{
		filepath.Join(resetEtcKubernetes, "kubelet.conf-*"),
		filepath.Join(resetEtcKubernetes, "kubelet.conf.bak-*"),
		filepath.Join(resetEtcKubernetes, "kubelet.conf.*~"),
		filepath.Join(resetEtcKubernetes, "kubeadm-client.conf*"),
		filepath.Join(resetEtcKubernetes, "ssl", "ca.crt-*"),
		filepath.Join(resetEtcKubernetes, "ssl", "ca.crt.*~"),
	}
}

// resetIdentityPresent 列出当前存在的身份文件（用于幂等判据与错误信息里的节点状态）。
func resetIdentityPresent(d Deps) []string {
	var out []string
	for _, p := range resetIdentityExactPaths() {
		if resetPathExists(d, p) {
			out = append(out, p)
		}
	}
	for _, pattern := range resetIdentityGlobs() {
		out = append(out, resetGlobMatches(d, pattern)...)
	}
	return append(out, resetDirEntries(d, resetPKIDir)...)
}

// resetRemoveIdentityFiles 删身份文件，返回这次真删掉的路径。
func resetRemoveIdentityFiles(d Deps) ([]string, error) {
	var removed []string
	for _, p := range resetIdentityExactPaths() {
		ok, err := resetRemoveAny(d, p)
		if err != nil {
			return removed, err
		}
		if ok {
			removed = append(removed, p)
		}
	}
	for _, pattern := range resetIdentityGlobs() {
		got, err := resetRemoveGlobFiles(d, pattern)
		if err != nil {
			return removed, err
		}
		removed = append(removed, got...)
	}
	// pki 目录只清内容、不删目录本身：目录的存在不构成身份，而它的属主/权限是节点的运行时约定。
	got, err := resetRemoveDirEntries(d, resetPKIDir)
	if err != nil {
		return removed, err
	}
	return append(removed, got...), nil
}

func resetRemainingKubeletIdentity(d Deps) []string {
	return resetIdentityPresent(d)
}

// ---- var-lib-kubelet ----

// resetRemoveVarLibKubelet 清 /var/lib/kubelet 下的内容（目录本身保留）。
//
// 先停 kubelet：它会把 config.yaml / 插件 socket 写回来，不停就是边删边长。
// resetKubeadmOwnedPaths 下的条目跳过不删（见那里的注释：kubeadm 缺失必须可见）。
func resetRemoveVarLibKubelet(ctx context.Context, d Deps) ([]string, error) {
	entries := resetDirEntries(d, resetVarLibKubelet)
	if len(entries) == 0 {
		return nil, nil
	}
	if _, err := resetStopKubelet(ctx, d); err != nil {
		return nil, fmt.Errorf("stopped at the \"stop kubelet\" step (nothing under /var/lib/kubelet deleted): %w", err)
	}
	return resetRemoveDirEntries(d, resetVarLibKubelet, resetKubeadmOwnedPaths...)
}

func resetRemainingVarLibKubelet(d Deps) []string {
	return resetDirEntries(d, resetVarLibKubelet)
}

// ---- cni ----

// resetRemoveCNI 清 CNI 配置与 CNI 运行时状态。
func resetRemoveCNI(_ context.Context, d Deps) ([]string, error) {
	var removed []string
	for _, dir := range []string{resetCNIConfDir, resetVarLibCNI} {
		got, err := resetRemoveDirEntries(d, dir)
		if err != nil {
			return removed, err
		}
		removed = append(removed, got...)
	}
	return removed, nil
}

func resetRemainingCNI(d Deps) []string {
	var out []string
	for _, dir := range []string{resetCNIConfDir, resetVarLibCNI} {
		out = append(out, resetDirEntries(d, dir)...)
	}
	return out
}

// ---- kube-conf ----

// resetRemoveKubeConf 清 /etc/kubernetes 下顶层的 *.conf（admin.conf / kubelet.conf 等 kubeconfig）。
//
// 只删文件、不递归删同名目录：`*.conf` 通配到目录时递归下去是"跟着一个模式删掉一棵树"，
// 那种删法出错的代价太大。同名目录会留在 Remaining 里被看见。
func resetRemoveKubeConf(_ context.Context, d Deps) ([]string, error) {
	return resetRemoveGlobFiles(d, filepath.Join(resetEtcKubernetes, "*.conf"))
}

func resetRemainingKubeConf(d Deps) []string {
	return resetGlobMatches(d, filepath.Join(resetEtcKubernetes, "*.conf"))
}

// ---- kubelet/kubeadm ----

// resetStopKubelet 按需停 kubelet，返回一句"节点现在的 kubelet 状态"（用于错误信息）。
//
// 仅在 systemctl 报告 active 时才停：本来就是 inactive 的节点不该因为一次 `stop` 的返回码
// 让整个 reset 失败（幂等）。非 systemd 节点上没有可停的 unit，这里如实返回"无法确认"，
// 该信息最终会出现在任何一步的错误信息里。
func resetStopKubelet(ctx context.Context, d Deps) (string, error) {
	if !d.Node.HasCommand("systemctl") {
		return "no systemctl on the node, cannot confirm whether kubelet is running (non-systemd node)", nil
	}
	state := d.Node.Output(ctx, "systemctl", "is-active", "kubelet")
	if state != "active" {
		return fmt.Sprintf("kubelet was not running to begin with (systemctl is-active kubelet = %s)", resetOrUnknown(state)), nil
	}
	out, err := d.Node.RunOK(ctx, "systemctl", "stop", "kubelet")
	if err != nil {
		return "", fmt.Errorf("failed to stop kubelet (systemctl stop kubelet exited non-zero, kubelet may still be running): %w (output: %s)",
			err, snippet(out, resetDetailSnippetMax))
	}
	return "kubelet stopped (systemctl stop kubelet completed)", nil
}

// ---- manifests 快照/还原 ----

// resetManifestFile 是 manifests 目录里一份非 .conf 清单的快照。
type resetManifestFile struct {
	path string
	data []byte
	mode os.FileMode
}

// resetSnapshotManifests 记下 manifests 目录里所有非 .conf 清单的原始内容与权限位。
//
// 为什么只留非 .conf：.conf 不在"必须保留"清单里（kubeconfig 类文件本来就要被清掉），
// 而 kubeadm reset 删掉的静态 Pod 清单是 .yaml/.yml，正是要救回来的那批。
func resetSnapshotManifests(d Deps) []resetManifestFile {
	var out []resetManifestFile
	for _, p := range resetDirEntries(d, resetManifestsDir) {
		if strings.HasSuffix(p, ".conf") || !d.Node.FileExists(p) {
			continue
		}
		data, ok := d.Node.ReadFile(p)
		if !ok {
			continue
		}
		out = append(out, resetManifestFile{path: p, data: data, mode: fileModeOf(d, p, 0o644)})
	}
	return out
}

// resetRestoreManifests 把 kubeadm reset 删掉的清单按原内容、原权限位写回。
//
// 还在的文件不重写：kubeadm 没动的清单不该因为我们而改变 mtime（"只读的观察"与
// "无谓的写"在审计上是两件事）。
func resetRestoreManifests(d Deps, snapshot []resetManifestFile) ([]string, error) {
	var restored []string
	for _, f := range snapshot {
		if d.Node.FileExists(f.path) {
			continue
		}
		if err := d.Node.WriteFile(f.path, f.data, f.mode); err != nil {
			return restored, fmt.Errorf("failed to restore %s (kubeadm reset deleted it, and the write-back also failed): %w", f.path, err)
		}
		restored = append(restored, f.path)
	}
	return restored, nil
}

// ---- 删路径的公共底座 ----

// resetPathExists 判路径是否存在（文件或目录；坏掉的符号链接会判 false，与 os.Stat 同语义）。
func resetPathExists(d Deps, path string) bool {
	return d.Node.FileExists(path) || d.Node.DirExists(path)
}

// resetDirEntries 列出目录下的条目（按名字排序）并返回完整路径。
//
// 排序是必须的：Removed/Remaining 是让人比对的结论，两次运行顺序不同就等于不可比。
// 目录不存在时返回 nil（这也是幂等路径：没什么可清的）。
func resetDirEntries(d Deps, dir string) []string {
	names := d.Node.ListDir(dir)
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, filepath.Join(dir, name))
	}
	return out
}

// resetGlobMatches 返回通配符匹配到的条目（按名字排序）的完整路径。
func resetGlobMatches(d Deps, pattern string) []string {
	dir := filepath.Dir(pattern)
	names := d.Node.Glob(pattern)
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, filepath.Join(dir, name))
	}
	return out
}

// resetRemoveAny 删一个文件或目录（符号链接删链接本身，不跟着目标走）。
//
// 返回的 bool 是"这一次确实删掉了"：删除前不存在就是 false。Removed 靠它而不是靠
// "我调了删除"，于是重跑同一台机器不会重复记账。
func resetRemoveAny(d Deps, path string) (bool, error) {
	if err := resetCheckRemovable(d, path); err != nil {
		return false, err
	}
	if !resetPathExists(d, path) {
		return false, nil
	}
	if err := d.Node.RemoveAll(path); err != nil {
		return false, fmt.Errorf("delete %s: %w", path, err)
	}
	return true, nil
}

// resetRemoveFile 只删文件；目录不碰（通配符匹配到目录时留给 Remaining 报告）。
func resetRemoveFile(d Deps, path string) (bool, error) {
	if !d.Node.FileExists(path) {
		return false, nil
	}
	return resetRemoveAny(d, path)
}

// resetRemoveDirEntries 删一个目录下的所有条目（不删目录本身）。
//
// skip 里的路径（或它们下面的路径）不删：那是别的角色的领地，删了就等于替它做决定。
func resetRemoveDirEntries(d Deps, dir string, skip ...string) ([]string, error) {
	var removed []string
	for _, path := range resetDirEntries(d, dir) {
		if resetInPrefix(path, skip) {
			continue
		}
		ok, err := resetRemoveAny(d, path)
		if err != nil {
			return removed, err
		}
		if ok {
			removed = append(removed, path)
		}
	}
	return removed, nil
}

// resetRemoveGlobFiles 删通配符匹配到的文件。
func resetRemoveGlobFiles(d Deps, pattern string) ([]string, error) {
	var removed []string
	for _, path := range resetGlobMatches(d, pattern) {
		ok, err := resetRemoveFile(d, path)
		if err != nil {
			return removed, err
		}
		if ok {
			removed = append(removed, path)
		}
	}
	return removed, nil
}

// resetCheckRemovable 是"能删什么"的最后一层判据（纯判据，不动作）。
//
// 三层，缺一不可：
//  1. 只有节点内的绝对路径才删（相对路径意味着 Deps.ToolsDir 没配对，删下去落点不明）；
//  2. 保留清单里的文件/目录树一律拒绝（kubelet.env、kubelet-config.yaml、manifests、
//     nginx.conf、containerd 配置……）；
//  3. 其余路径必须落在允许清理的前缀内（nodeio.SafeRemovePrefix 提供同一个语义的实现，
//     这里复用它而不是再写一遍字符串前缀判断）。
//
// 拦下来的都是"路径算错了"这类 bug，所以是 error 而不是跳过：跳过会让节点停在一个
// 没人看得出来的中间态。
func resetCheckRemovable(d Deps, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("refusing to delete %q: reset only deletes absolute paths inside the node (is Deps.ToolsDir empty?)", path)
	}
	clean := filepath.Clean(path)
	if resetPathInList(clean, resetKeepPaths) || resetInPrefix(clean, resetKeepPrefixes) {
		return fmt.Errorf("refusing to delete %s: it is on reset's keep list (kubelet.env / kubelet-config.yaml / "+
			"static Pod manifests in manifests / nginx.conf / containerd config)", path)
	}
	allowed := resetAllowedPrefixes
	if toolsDir := strings.TrimSpace(d.ToolsDir); toolsDir != "" {
		// 复制一份再追加：不能把 Deps.ToolsDir 塞进包级切片（下一次调用会看到上一次的值）。
		allowed = append(append([]string(nil), resetAllowedPrefixes...), toolsDir)
	}
	if !nodeio.SafeRemovePrefix(clean, allowed...) {
		return fmt.Errorf("refusing to delete %s: it is not under a prefix reset may clean (%s)", path, strings.Join(allowed, ", "))
	}
	return nil
}

// resetPathInList 判路径是否等于列表里的某一项（都先 Clean）。
func resetPathInList(path string, list []string) bool {
	for _, item := range list {
		if path == filepath.Clean(item) {
			return true
		}
	}
	return false
}

// resetInPrefix 判路径是否等于某个前缀，或落在它下面。
func resetInPrefix(path string, prefixes []string) bool {
	clean := filepath.Clean(path)
	for _, prefix := range prefixes {
		p := filepath.Clean(prefix)
		if clean == p || strings.HasPrefix(clean, p+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// resetOrUnknown 把空输出显示成 unknown，避免出现 `= ` 这种读不出信息的话。
func resetOrUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return s
}
