package actions

// 本文件是白名单第 2 个动作 `prep` 的实现（动作契约 §2.2）：开不可逆窗口**之前**的节点准备。
//
// 三个贯穿全篇的取舍，先写在最前面：
//
//  1. **顺序**：prep 要修的正是 internal/gate 会判 FAIL 的那几项（swap / 内核参数 / containerd
//     配置），所以这里**绝不**调 gate.Check / gate.Fails 做前置门禁——那等于"坏机器永远修不好"。
//     门禁是 prep **之后**由 verify 干的活。
//  2. **幂等**：每一步先比对再写，内容一致就计入 Skipped；只有 containerd 的 config.toml
//     **真的改了**才重启 containerd（旧实现无条件重启，契约要求按需）。
//  3. **失败要指名道姓**：错误信息必须能看出是哪一步、哪个文件、哪条命令没做到。唯一的宽容点
//     是 NTP（门禁不查它、旧实现只 warn），它失败只记进 Skipped 并写明原因。
//
// 这里不做的事（做了就是引入第二份实现或越界）：不生成/不执行任何 shell 脚本、不 `sh -c`；
// 不从控制面拷 /opt/cni/bin 或 runc（PrepArgs 里没有它们，gate 已把 Env.CNIBins / Env.RuncOK
// 当硬前提）；不拉镜像（那是 verify.PullImages 的活，默认关闭）；不读 hub、不联网。

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
)

// prep 的固定落点。全部是**节点内**绝对路径：nodeio 的每个方法自己会套根前缀，
// 只有需要真实宿主机路径（os.Stat 取权限位）时才再调一次 deps.Node.Path——套两次前缀
// 会把内容写到 `<root><root>/…`，文件"写成功"却谁也读不到。
const (
	prepModulesLoadPath      = "/etc/modules-load.d/k8s.conf"
	prepSysctlPath           = "/etc/sysctl.d/99-kubernetes-cri.conf"
	prepFstabPath            = "/etc/fstab"
	prepHostsPath            = "/etc/hosts"
	prepProcSwapsPath        = "/proc/swaps"
	prepContainerdDir        = "/etc/containerd"
	prepContainerdConfigPath = prepContainerdDir + "/config.toml"
	prepCertsDir             = prepContainerdDir + "/certs.d"
	prepHostsTOMLName        = "hosts.toml"
	// prepFileMode 是写这些配置用的权限：0644，与旧脚本的 `install -m 0644` 一致。
	// 它们都不含凭据，且要被 kubelet / containerd / 运维工具读，收紧只会平白制造读不到的故障。
	prepFileMode = os.FileMode(0o644)
	// prepDirMode 是 prep 要建的目录的权限：0755。
	// 取舍：这些目录（CNI 插件、静态 Pod 清单、nginx 代理清单、containerd 配置）由 root 写、
	// 由节点上的 kubelet/containerd 以及运维排障读，0755 与各发行版对这些目录的默认一致；
	// 里面没有凭据，所以不需要 0700，也不该引入仓库里其他地方没有的权限模型。
	prepDirMode = os.FileMode(0o755)
)

// prepModules 是写进 modules-load.d 的模块清单（顺序与旧脚本一致，一行一个）。
var prepModules = []string{"overlay", "br_netfilter", "nf_conntrack", "nft_ct", "dummy"}

// prepPlainModules 是"直接 modprobe 即可"的那些模块；dummy 单独处理（它要带 numdummies=0）。
// 从 prepModules 派生而不是另写一份字面量：两份清单漂移的表现是"文件里写了、实际没加载"。
var prepPlainModules = prepModules[:len(prepModules)-1]

// prepDirs 是 prep 要确保存在的目录（与旧脚本 `mkdir -p` 的清单逐项一致）。
var prepDirs = []string{
	"/opt/cni/bin",
	"/etc/cni/net.d",
	"/var/lib/cni",
	"/etc/kubernetes/manifests",
	"/etc/nginx",
	prepContainerdDir,
}

// prepSysctlFile 是 /etc/sysctl.d/99-kubernetes-cri.conf 的内容，逐项照抄旧脚本
// `internal/move/scripts/nodeferry-node-join.sh` 的 write_sysctl（键与值都不得凭记忆改）。
// 这些值与 gate 的 expectedSysctl 是同一批基线：kubelet 在 protectKernelDefaults: true 下会硬校验。
const prepSysctlFile = `# node join settings (aligned with kubespray preinstall)
net.ipv4.ip_forward = 1
net.bridge.bridge-nf-call-iptables = 1
net.bridge.bridge-nf-call-arptables = 1
net.bridge.bridge-nf-call-ip6tables = 1
# kubelet protectKernelDefaults: true enforces the following 6 items
kernel.keys.root_maxbytes = 25000000
kernel.keys.root_maxkeys = 1000000
kernel.panic = 10
kernel.panic_on_oops = 1
vm.overcommit_memory = 1
vm.panic_on_oom = 0
fs.inotify.max_user_instances = 8192
`

// prep 的 nvidia 注入标记，与只读门禁 internal/move/runtimeconfig.go 的
// normalizeContainerdConfig 保持一致：那边把这两类差异当"按预期可忽略"，
// 写侧就必须把同一批内容搬过去（见 prepMergeContainerdConfig）。
const (
	prepNvidiaRuntimeMarker = "runtimes.nvidia"
	prepConfDImportDir      = "/etc/containerd/conf.d/"
)

// Prep 执行节点侧准备（白名单第 2 个动作），按固定顺序做 7 件事：
//
//  1. /etc/modules-load.d/k8s.conf + modprobe
//  2. swap（开着才 swapoff -a 并注释 /etc/fstab 里的 swap 行）
//  3. /etc/sysctl.d/99-kubernetes-cri.conf + sysctl --system
//  4. /etc/hosts（主机名不可解析时补 127.0.1.1 <hostname>）
//  5. timedatectl set-ntp true
//  6. mkdir -p 六个目录
//  7. 运行时配置（containerd config.toml + certs.d），只有 config.toml 真改了才重启 containerd
//
// 顺序固定是为了让失败可定位：任何一步出错都返回错误，并说明"哪一项没做到"；
// 出错时已经完成的部分照旧留在结果里（调用方据此知道现场被改到哪一步）。
//
// 这里不自己做 root 判定：写不进去时 nodeio 会把 errno 带出来，比"猜当前用户是谁"准。
func Prep(ctx context.Context, d Deps, args contract.PrepArgs) (contract.PrepResult, error) {
	var res contract.PrepResult

	// 1. 内核模块：先持久化清单，再逐个 modprobe（每条命令单独调用，绝不 sh -c）。
	changed, err := prepWriteIfChanged(d, prepModulesLoadPath, []byte(strings.Join(prepModules, "\n")+"\n"), prepFileMode)
	if err != nil {
		return res, fmt.Errorf("prep step: failed to write kernel module list: %w", err)
	}
	for _, mod := range prepPlainModules {
		if _, err := d.Node.RunOK(ctx, "modprobe", mod); err != nil {
			// 旧脚本这里写的是 `|| true`。不吞：模块没加载的表现是"内核参数设不上/overlay 不可用"，
			// 那时门禁只会报一句"内核参数不符"，排障的人要绕一大圈才知道是模块没进来。
			return res, fmt.Errorf("prep step: failed to load kernel module %s (list written to %s, but module not loaded into the kernel): %w",
				mod, prepModulesLoadPath, err)
		}
	}
	// dummy 单独一条：numdummies=0 表示只加载模块、不建 dummy 网卡（建了会多出一堆无用接口）。
	if _, err := d.Node.RunOK(ctx, "modprobe", "dummy", "numdummies=0"); err != nil {
		return res, fmt.Errorf("prep step: failed to load kernel module dummy numdummies=0: %w", err)
	}
	if changed {
		res.Applied = append(res.Applied, prepEntry(prepModulesLoadPath, "wrote 5 module names and loaded them with modprobe"))
	} else {
		res.Skipped = append(res.Skipped, prepEntry(prepModulesLoadPath, "content identical, modules already loaded"))
	}

	// 2. swap：只认事实，开着才动。判定用节点上的 swapon/ /proc/swaps，不看任何外部记忆。
	devices, known := prepSwapDevices(ctx, d)
	switch {
	case !known:
		// 判不了就不动：宁可留着 swap 让门禁去报，也不做"猜一台机器有没有 swap"这种动作。
		res.Skipped = append(res.Skipped, prepEntry(prepProcSwapsPath, "cannot read swap state, treated as off (not changed)"))
	case devices == 0:
		res.Skipped = append(res.Skipped, prepEntry(prepProcSwapsPath, "swap is off, nothing to do"))
	default:
		if _, err := d.Node.RunOK(ctx, "swapoff", "-a"); err != nil {
			return res, fmt.Errorf("prep step: failed to turn off swap (swapoff -a, %d device(s) still on): %w", devices, err)
		}
		fstabChanged, fstabExists, err := prepCommentSwapInFstab(d)
		if err != nil {
			return res, fmt.Errorf("prep step: failed to comment out swap lines in %s: %w", prepFstabPath, err)
		}
		switch {
		case !fstabExists:
			res.Applied = append(res.Applied, prepEntry(prepFstabPath, "ran swapoff -a (file does not exist, nothing to comment out)"))
		case fstabChanged:
			res.Applied = append(res.Applied, prepEntry(prepFstabPath, "ran swapoff -a, swap lines commented out"))
		default:
			res.Skipped = append(res.Skipped, prepEntry(prepFstabPath, "ran swapoff -a, no swap lines to comment out"))
		}
	}

	// 3. sysctl：先比对再写，然后无条件 sysctl --system（内容没变也要执行：内核参数可能是运行期
	// 被改回去的，这句话是"把文件里的值落到内核"的唯一保证）。
	changed, err = prepWriteIfChanged(d, prepSysctlPath, []byte(prepSysctlFile), prepFileMode)
	if err != nil {
		return res, fmt.Errorf("prep step: failed to write kernel parameters: %w", err)
	}
	if _, err := d.Node.RunOK(ctx, "sysctl", "--system"); err != nil {
		return res, fmt.Errorf("prep step: %s written, but sysctl --system failed (kernel parameters not in effect): %w", prepSysctlPath, err)
	}
	if changed {
		res.Applied = append(res.Applied, prepEntry(prepSysctlPath, "wrote kernel parameters and applied them with sysctl --system"))
	} else {
		res.Skipped = append(res.Skipped, prepEntry(prepSysctlPath, "content identical, re-applied with sysctl --system"))
	}

	// 4. /etc/hosts：kubelet 用 hostname 当 Node 名，解析不了就注册不上。
	hostname := d.Node.Output(ctx, "hostname")
	switch {
	case hostname == "":
		res.Skipped = append(res.Skipped, prepEntry(prepHostsPath, "cannot get hostname, not changed"))
	default:
		if _, err := d.Node.RunOK(ctx, "getent", "hosts", hostname); err == nil {
			res.Skipped = append(res.Skipped, prepEntry(prepHostsPath, "hostname "+hostname+" already resolves"))
			break
		}
		if prepHostsHasLine(d, "127.0.1.1 "+hostname) {
			// 幂等：getent 不可用的机器上（非 glibc），上一轮 prep 写的行不会让 getent 成功，
			// 不查一遍就会每跑一次多一行。
			res.Skipped = append(res.Skipped, prepEntry(prepHostsPath, "127.0.1.1 "+hostname+" already exists"))
			break
		}
		if err := prepAppendHostsLine(d, hostname); err != nil {
			return res, fmt.Errorf("prep step: failed to append to %s: %w", prepHostsPath, err)
		}
		res.Applied = append(res.Applied, prepEntry(prepHostsPath, "appended 127.0.1.1 "+hostname))
	}

	// 5. NTP：失败不算错（门禁不查它，旧实现也只 warn），但必须留下痕迹让人去确认时间同步。
	if _, err := d.Node.RunOK(ctx, "timedatectl", "set-ntp", "true"); err != nil {
		res.Skipped = append(res.Skipped, prepEntry("timedatectl set-ntp true", "failed: "+err.Error()+"; time sync needs manual confirmation"))
	} else {
		res.Applied = append(res.Applied, prepEntry("timedatectl set-ntp true", "enabled NTP time sync"))
	}

	// 6. 目录：先看存不存在，好让结果里能区分"建了"与"本来就有"。
	for _, dir := range prepDirs {
		existed := d.Node.DirExists(dir)
		if err := d.Node.MkdirAll(dir, prepDirMode); err != nil {
			return res, fmt.Errorf("prep step: failed to create directory %s: %w", dir, err)
		}
		if existed {
			res.Skipped = append(res.Skipped, prepEntry(dir, "directory already exists"))
		} else {
			res.Applied = append(res.Applied, prepEntry(dir, "directory created"))
		}
	}

	// 7. 运行时配置。Runtime 为空就是"本批次不带运行时配置"，一个字节都不许动 containerd。
	if args.Runtime == nil {
		res.Skipped = append(res.Skipped, prepEntry(prepContainerdConfigPath, "no runtime config issued this time, left as is"))
		return res, nil
	}
	if err := prepApplyRuntimeConfig(ctx, d, *args.Runtime, &res); err != nil {
		return res, err
	}
	return res, nil
}

// prepEntry 拼一条结果记录："路径（说明）"。
//
// 契约要的是"供日志与报告照抄"的可读条目，不是机器解析的路径清单；所以非文件步骤
// （timedatectl / modprobe 这类）把动作本身写进路径位，读者一眼能看出这一步做了什么。
func prepEntry(path, note string) string { return path + " (" + note + ")" }

// prepWriteIfChanged 逐字节比对后**才**写，返回是否真的写了。
//
// 用字节比较而不是语义比较：写侧要的是"写出去的就是我打算写的那份"，而且合并是确定性的
// （同一份 desired/current 第二次必然得到同一份内容 → 直接走 Skipped，不重启 containerd）。
// 只读门禁那套归一化判等是"该不该告警"的策略，不搬到写侧来。
func prepWriteIfChanged(d Deps, path string, data []byte, mode os.FileMode) (bool, error) {
	if current, ok := d.Node.ReadFile(path); ok && bytes.Equal(current, data) {
		return false, nil
	}
	if err := d.Node.WriteFile(path, data, mode); err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	return true, nil
}

// prepSwapDevices 数当前开着的 swap 设备数；known=false 表示判不了。
//
// 口径与 nodefacts.EnvFacts.SwapOn 一致（swapon --show=NAME --noheadings，数非空行），
// 但**不**为了一个字段去调 CollectFacts（那是三十几条命令）。swapon 不在或执行失败时
// 退回读 /proc/swaps：多一条退路不等于放宽判据——两边都读不到仍然是"判不了"，不动节点。
func prepSwapDevices(ctx context.Context, d Deps) (int, bool) {
	if d.Node.HasCommand("swapon") {
		if out, err := d.Node.RunOK(ctx, "swapon", "--show=NAME", "--noheadings"); err == nil {
			n := 0
			for _, line := range strings.Split(out, "\n") {
				if strings.TrimSpace(line) != "" {
					n++
				}
			}
			return n, true
		}
	}
	data, ok := d.Node.ReadFile(prepProcSwapsPath)
	if !ok {
		return 0, false
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		// 第一行是表头（Filename Type Size Used Priority），不算设备。
		if len(fields) == 0 || fields[0] == "Filename" {
			continue
		}
		n++
	}
	return n, true
}

// prepCommentSwapInFstab 把 /etc/fstab 里仍是注释外的 swap 行注释掉（行首加 "# "）。
//
// 判据用**字段**而不是旧脚本的 sed 正则（`\sswap\s`）：fstab 是空白分隔的六字段表，
// 第三个字段是文件系统类型，等于 swap 才是 swap 行。原行内容一字不改（不重排、不折叠空白），
// 因为 fstab 是引导期就读的文件，动到字段就是机器起不来的风险。
//
// 返回 changed（是否改了）、exists（文件在不在）。
func prepCommentSwapInFstab(d Deps) (changed, exists bool, err error) {
	data, ok := d.Node.ReadFile(prepFstabPath)
	if !ok {
		return false, false, nil
	}
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		if !prepIsActiveSwapLine(line) {
			continue
		}
		lines[i] = "# " + line
		changed = true
	}
	if !changed {
		return false, true, nil
	}
	mode := fileModeOf(d, prepFstabPath, prepFileMode)
	if err := d.Node.WriteFile(prepFstabPath, []byte(strings.Join(lines, "\n")), mode); err != nil {
		return false, true, fmt.Errorf("write %s: %w", prepFstabPath, err)
	}
	return true, true, nil
}

// prepIsActiveSwapLine 判定一行 fstab 是不是"还在生效的 swap 行"。
//
// 已注释的行一律不动：重复加前缀会把 `#UUID=…` 变成 `# #UUID=…`，语义上仍是注释，
// 但每跑一次 prep 就多一层噪声——幂等要求"每次跑出来的字节都一样"。
// 表单里的换行结尾也原样保留（调用方按 \n 切再拼回去，不重排）。
func prepIsActiveSwapLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return false
	}
	fields := strings.Fields(trimmed)
	return len(fields) >= 3 && fields[2] == "swap"
}

// prepHostsHasLine 判断 /etc/hosts 里是否已有某一行（去首尾空白后比较）。
func prepHostsHasLine(d Deps, want string) bool {
	data, ok := d.Node.ReadFile(prepHostsPath)
	if !ok {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// prepAppendHostsLine 把 `127.0.1.1 <hostname>` 追加到 /etc/hosts 末尾（文件不存在则新建）。
//
// 追加而不是改写：/etc/hosts 里可能有别人（运维、云厂商 agent）写的行，prep 只负责补自己那一行。
// 结尾换行的处理是为了"不把两行粘成一行"——最后一个没有 \n 的文件直接拼会造出
// `…localhost127.0.1.1 gpu-1` 这种既解析不了又难排查的内容。
func prepAppendHostsLine(d Deps, hostname string) error {
	line := "127.0.1.1 " + hostname
	content := string(mustRead(d, prepHostsPath))
	switch {
	case content == "":
		content = line + "\n"
	case strings.HasSuffix(content, "\n"):
		content += line + "\n"
	default:
		content += "\n" + line + "\n"
	}
	mode := fileModeOf(d, prepHostsPath, prepFileMode)
	if err := d.Node.WriteFile(prepHostsPath, []byte(content), mode); err != nil {
		return fmt.Errorf("write %s: %w", prepHostsPath, err)
	}
	return nil
}

// mustRead 读节点上的文件，读不到就当空内容（"文件不存在"在这些调用点是正常状态）。
func mustRead(d Deps, path string) []byte {
	data, _ := d.Node.ReadFile(path)
	return data
}

// prepApplyRuntimeConfig 落运行时配置：先 config.toml，再 certs.d 的每个前缀。
//
// 两条不同的处置规则，理由是它们对 containerd 的意义不同：
//   - config.toml 只在进程启动时读一次 → 改了必须重启（也只有真改了才重启）；
//   - certs.d/<前缀>/hosts.toml 是拉镜像时按前缀现查的目录 → 改了不需要重启。
func prepApplyRuntimeConfig(ctx context.Context, d Deps, rt contract.RuntimeConfig, res *contract.PrepResult) error {
	if len(bytes.TrimSpace(rt.ConfigTOML)) == 0 {
		// 空配置写下去 containerd 直接起不来，而这一步在窗口之前——宁可不写并报错。
		return fmt.Errorf("prep step: the issued %s is empty, refusing to overwrite (an empty config would stop containerd from starting)", prepContainerdConfigPath)
	}
	current := mustRead(d, prepContainerdConfigPath)
	merged, injected := prepMergeContainerdConfig(rt.ConfigTOML, current)

	if bytes.Equal(merged, current) {
		res.Skipped = append(res.Skipped, prepEntry(prepContainerdConfigPath, "content identical, not changed"))
	} else {
		note := "wrote new config"
		if injected {
			note = "wrote new config and kept the nvidia injection already on the node"
		}
		if len(current) > 0 {
			backup := fmt.Sprintf("%s.bak-%d", prepContainerdConfigPath, time.Now().Unix())
			// 备份固定 0644：它是给人回滚看的快照，不参与 containerd 启动，所以不复制原文件的权限位。
			if err := d.Node.WriteFile(backup, current, prepFileMode); err != nil {
				return fmt.Errorf("prep step: failed to back up old %s to %s: %w", prepContainerdConfigPath, backup, err)
			}
			note += ", old file backed up as " + backup
		}
		if err := d.Node.WriteFile(prepContainerdConfigPath, merged, prepFileMode); err != nil {
			return fmt.Errorf("prep step: failed to write %s: %w", prepContainerdConfigPath, err)
		}
		res.Applied = append(res.Applied, prepEntry(prepContainerdConfigPath, note))

		if _, err := d.Node.RunOK(ctx, "systemctl", "restart", "containerd"); err != nil {
			return fmt.Errorf("prep step: config written to %s, but systemctl restart containerd failed: %w", prepContainerdConfigPath, err)
		}
		res.ContainerdRestarted = true
	}

	// 前缀排序后再写：结果列表与日志的顺序必须稳定，否则每跑一次报告都在抖。
	prefixes := make([]string, 0, len(rt.CertsD))
	for prefix := range rt.CertsD {
		prefixes = append(prefixes, prefix)
	}
	slices.Sort(prefixes)
	for _, prefix := range prefixes {
		path, err := prepCertsHostsPath(prefix)
		if err != nil {
			return fmt.Errorf("prep step: %w", err)
		}
		content := rt.CertsD[prefix]
		if len(bytes.TrimSpace(content)) == 0 {
			return fmt.Errorf("prep step: the issued %s is empty, refusing to write", path)
		}
		if cur, ok := d.Node.ReadFile(path); ok && bytes.Equal(cur, content) {
			res.Skipped = append(res.Skipped, prepEntry(path, "content identical, not changed"))
			continue
		}
		if err := d.Node.WriteFile(path, content, prepFileMode); err != nil {
			return fmt.Errorf("prep step: failed to write %s: %w", path, err)
		}
		res.Applied = append(res.Applied, prepEntry(path, "written (certs.d does not need a containerd restart)"))
	}
	return nil
}

// prepCertsHostsPath 由 registry 前缀算出 hosts.toml 的节点内路径，并挡住越界的写法。
//
// 前缀直接变成 certs.d 下的目录名，所以只允许"落在 certs.d 之内的相对路径"：允许嵌套
// （containerd 2.x 支持带仓库路径的前缀，如 `registry.example.com/proj/hosts.toml`），
// 但拒绝空串、绝对路径与任何 `..`——`../../etc/cron.d` 这种前缀若原样拼进去，写下的就是
// certs.d 之外的文件。路径拼接这种事不该靠调用方自觉。
func prepCertsHostsPath(prefix string) (string, error) {
	// 用 path 而不是 filepath：这是**节点内**（Linux）的路径，分隔符语义必须与目标一致，
	// 不能随"agent 跑在哪种宿主上"变化（测试在 macOS 上跑，两者恰好相同，容易掩盖这一点）。
	clean := path.Clean(prefix)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return "", fmt.Errorf("invalid certs.d prefix %q: must be a relative directory under certs.d (rejects empty string, absolute paths and ..)", prefix)
	}
	return path.Join(prepCertsDir, clean, prepHostsTOMLName), nil
}

// prepImport 是 current 里一条"只引用 /etc/containerd/conf.d/"的 imports 行及其所在表。
type prepImport struct {
	path   string // canonical path of the containing table; empty string for top-level keys
	header string // original header line of the containing table (quote/dot style kept); empty string at top level
	line   string // original imports line
}

// prepChunk 是 current 里一段 nvidia 运行时段落（表头 + 它的键行）。
type prepChunk struct {
	path  string   // canonical table path, used for deduplication
	lines []string // original lines; the first line is the header
}

// prepMergeContainerdConfig 把 current 里"按预期由 GPU Operator 注入"的内容补进 desired。
//
// 为什么必须有这一步：desired 是**目标控制面**现取的 config.toml，而控制面没有 GPU，
// 天然不含 nvidia 运行时；整份覆盖会把 GPU 节点上的运行时抹掉，节点上带 GPU 的 Pod 从此起不来
// （动作契约 §2.2 GGT）。目标集群没有 GPU 不等于目标节点没有 GPU，这正是"每批次每目标取一次"
// 这个粒度掩盖不了的那一项。
//
// 保留哪些内容，标记与只读门禁 internal/move/runtimeconfig.go 的 normalizeContainerdConfig
// 严格一致（这里是那两处判据的副本：U 阶段不允许动 move 包，所以只能复制，靠测试钉住同一批形态）：
//
//   - 表路径含 "runtimes.nvidia"（大小写不敏感）的整段子树，含其 .options 等子表；
//   - 只引用 /etc/containerd/conf.d/ 的 imports 行（引用别处的 imports 不算，那是真差异）。
//
// 两边认同一批标记是硬要求：否则会出现"门禁说这点差异可忽略、prep 却把它删了"的自相矛盾。
//
// **局限（务必知道）**：这是**行导向的段落搬运，不是完整的 TOML 归并**。它不解析 TOML，
// 因此下面这些形态认不出来（与 normalizeContainerdConfig 的局限相同）：
//
//   - 跨行的多行数组/多行字符串（`imports = [` 换行后再列路径）；
//   - 注释或字符串字面量里出现 "runtimes.nvidia"（会被当成真表头）；
//   - 把 nvidia 的键混进别的表（键级合并不做，只按整段搬）。
//
// 段落按原样追加到 desired 末尾，靠 TOML 的表头语义保证归属（表头是绝对路径，
// 不依赖前后顺序）。desired 里已有**同一规范表路径**的段落则不重复搬——
// 这正是"两边都有 → 不重复"的那条要求。
//
// 返回值：合并后的内容，以及是否从 current 搬了东西（调用方据此解释这次为什么改动了文件）。
func prepMergeContainerdConfig(desired, current []byte) ([]byte, bool) {
	var (
		chunks  []prepChunk
		imports []prepImport
		// path/header 跟踪当前所在表，供 imports 定位（nvidia 段落另用 inNvidia 跟踪）。
		path, header string
		inNvidia     bool
	)
	for _, raw := range strings.Split(string(current), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") {
			path, header = prepCanonicalTablePath(line), raw
			inNvidia = strings.Contains(strings.ToLower(path), prepNvidiaRuntimeMarker)
			if inNvidia {
				chunks = append(chunks, prepChunk{path: path, lines: []string{raw}})
			}
			continue
		}
		if inNvidia {
			// nvidia 段里的每一行（含它内部的 imports/注释/空行）都属于这一段，整段搬。
			// 判断顺序与 normalizeContainerdConfig 一致：先看是不是在 nvidia 子树里，再看 imports。
			chunks[len(chunks)-1].lines = append(chunks[len(chunks)-1].lines, raw)
			continue
		}
		if prepIsConfDOnlyImports(line) {
			imports = append(imports, prepImport{path: path, header: header, line: raw})
		}
	}
	for i := range chunks {
		chunks[i].lines = prepTrimTrailingBlank(chunks[i].lines)
	}

	injected := false

	// imports 先处理：它可能落在顶层，而顶层键必须排在**第一张表之前**，否则 TOML 会把它
	// 归给上一张表（语义直接变了）。desired 里已有同类 imports 就不动。
	if len(imports) > 0 && !prepHasConfDImports(desired) {
		lines := strings.Split(string(desired), "\n")
		for _, im := range prepUniqueImports(imports) {
			lines = prepInsertImportsLine(lines, im)
			injected = true
		}
		desired = []byte(strings.Join(lines, "\n"))
	}

	out := string(desired)
	desiredPaths := prepTablePaths(desired)
	for _, c := range chunks {
		if desiredPaths[c.path] {
			continue // desired already has the same canonical table path: not moved twice ("both sides have it -> not duplicated")
		}
		out = prepAppendBlock(out, c.lines)
		injected = true
	}
	return []byte(out), injected
}

// prepUniqueImports 按行文本去重：同一份 current 里出现两条一样的 imports 时，
// 插两遍不会更正确，只会让写出去的文件多一行噪声。
func prepUniqueImports(in []prepImport) []prepImport {
	seen := make(map[string]bool, len(in))
	out := make([]prepImport, 0, len(in))
	for _, im := range in {
		if seen[im.line] {
			continue
		}
		seen[im.line] = true
		out = append(out, im)
	}
	return out
}

// prepInsertImportsLine 把一条 imports 行插进 desired 的合适位置。
//
// 位置不是随便挑的：TOML 里裸键归属于"最近一张表"，所以顶层键必须插在第一张表头之前，
// 表内键必须紧跟它那张表头。
func prepInsertImportsLine(lines []string, im prepImport) []string {
	if im.path == "" {
		idx := len(lines)
		for i, raw := range lines {
			if strings.HasPrefix(strings.TrimSpace(raw), "[") {
				idx = i
				break
			}
		}
		return prepInsertAt(lines, idx, im.line)
	}
	for i, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "[") && prepCanonicalTablePath(trimmed) == im.path {
			return prepInsertAt(lines, i+1, im.line)
		}
	}
	// desired 里没有这张表：连表头一起补在末尾。用 current 的**原始**表头而不是规范路径——
	// `plugins."io.containerd.cri.v1.runtime"` 与 `plugins.io.containerd.cri.v1.runtime`
	// 看起来像同一张表，实际不是（后者是四层嵌套表）。
	return append(append([]string{}, lines...), im.header, im.line)
}

// prepInsertAt 在 idx 处插入一行（idx 等于长度时即追加）。
func prepInsertAt(lines []string, idx int, line string) []string {
	out := make([]string, 0, len(lines)+1)
	out = append(out, lines[:idx]...)
	out = append(out, line)
	out = append(out, lines[idx:]...)
	return out
}

// prepAppendBlock 把一段原始行追加到内容末尾，并保证段落之间有换行（绝不把表头粘到上一行上）。
func prepAppendBlock(content string, lines []string) string {
	if content != "" {
		if !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if !strings.HasSuffix(content, "\n\n") {
			content += "\n" // blank line between sections: the merged file is meant for humans to read and roll back
		}
	}
	return content + strings.Join(lines, "\n") + "\n"
}

// prepTablePaths 收下内容里所有表头的规范路径（用于"desired 里已有等价段"的判定）。
func prepTablePaths(content []byte) map[string]bool {
	out := map[string]bool{}
	for _, raw := range strings.Split(string(content), "\n") {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "[") {
			out[prepCanonicalTablePath(trimmed)] = true
		}
	}
	return out
}

// prepTrimTrailingBlank 去掉段落末尾的空行（段落之间由 prepAppendBlock 统一补空行）。
// 第一行（表头）永远保留：空表也代表"这里注入过一段配置"。
func prepTrimTrailingBlank(lines []string) []string {
	end := len(lines)
	for end > 1 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return lines[:end]
}

// prepHasConfDImports 判断内容里是否已经有"只引用 /etc/containerd/conf.d/"的 imports 行。
func prepHasConfDImports(content []byte) bool {
	for _, raw := range strings.Split(string(content), "\n") {
		if prepIsConfDOnlyImports(strings.TrimSpace(raw)) {
			return true
		}
	}
	return false
}

// 下面三个判据（prepIsConfDOnlyImports / prepQuotedStrings / prepCanonicalTablePath）是
// internal/move/runtimeconfig.go 里同名判据的副本：那边未导出，而本任务不允许改 move 包。
// **两边必须一起改**——它们定义了"哪些差异按预期可忽略"，门禁放行而 prep 抹掉就是最坏的一类不一致。
// prep_test.go 用同一批形态把这三处钉住。

// prepIsConfDOnlyImports 判断这行 imports 是否**只**引用 /etc/containerd/conf.d/ 下的文件。
// 只要出现别的路径（例如被手工塞进来的 /root/mirror.toml），就照旧算真差异。
func prepIsConfDOnlyImports(line string) bool {
	rest, ok := strings.CutPrefix(line, "imports")
	if !ok {
		return false
	}
	rest = strings.TrimSpace(rest)
	if !strings.HasPrefix(rest, "=") {
		return false
	}
	paths := prepQuotedStrings(rest)
	if len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if !strings.HasPrefix(p, prepConfDImportDir) {
			return false
		}
	}
	return true
}

// prepQuotedStrings 取出字符串字面量（只处理本文件用得到的形态：单行 TOML 数组）。
func prepQuotedStrings(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		q := s[i]
		if q != '"' && q != '\'' {
			continue
		}
		j := strings.IndexByte(s[i+1:], q)
		if j < 0 {
			return out
		}
		out = append(out, s[i+1:i+1+j])
		i += j + 1
	}
	return out
}

// prepCanonicalTablePath 把 TOML 表头归一成点连路径：
//
//	[plugins."io.containerd.cri.v1.runtime".containerd] → plugins.io.containerd.cri.v1.runtime.containerd
//
// 引号与空白不带语义，去掉后两侧才可比；大小写**保留**（TOML 的键区分大小写）。
func prepCanonicalTablePath(line string) string {
	inner := strings.TrimSpace(line)
	for strings.HasPrefix(inner, "[") {
		inner = inner[1:]
	}
	for strings.HasSuffix(inner, "]") {
		inner = inner[:len(inner)-1]
	}
	inner = strings.NewReplacer(`"`, "", `'`, "", " ", "", "\t", "").Replace(inner)
	return strings.Trim(inner, ".")
}
