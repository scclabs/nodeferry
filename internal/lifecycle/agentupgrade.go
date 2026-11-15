package lifecycle

// `agent upgrade` 与 `agent uninstall` 的**节点本机**那一半（设计稿 §6.3）。
//
// 两个动作的复用什么、不复用什么都值得写下来：
//   - upgrade 复用 `payload.Install`：它本来就是"内容一致就不换、否则同目录 tmp + rename 原子替换、
//     旧的备份成 .bak"——设计稿 §6.3 那五步就是这么定的，升级与安装**共用同一份替换实现**，
//     免得两处的原子性各自演化；
//   - uninstall 不复用安装：它是把安装做过的事**反过来做**（停服务、删单元、清目录），
//     唯一必须共用的东西是"机器是谁"（machine-id）与单元名。
//
// 两者都必须**幂等**：重复升级同一份二进制不改任何文件、不重启服务；重复卸载一台已经干净的机器
// 是成功而不是失败（"已经没有了"就是"卸干净了"）。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/payload"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/systemd"
)

// ---------------------------------------------------------------------------
// 升级（节点本机）

// UpgradeOptions 是节点本机升级的输入。
type UpgradeOptions struct {
	// SelfPath 是"要装上去的那一份"；空 = 当前进程自己（执行机推过来的就是它）。
	SelfPath string
	// BinaryPath 覆盖落点；空 = ~/.nodeferry/bin/nodeferry。
	BinaryPath string
	// UnitDir 覆盖单元目录（测试用）。
	UnitDir string
	// Wait 是重启后等 active 的最长时间（<=0 用默认值）。
	Wait   time.Duration
	Runner Runner
	Paths  identity.Paths
	Log    *slog.Logger
}

// UpgradeLocal 是节点本机的升级结果。
//
// 它不是"命令跑完了"的记录，而是"这台机器现在是什么样"：changed 说文件换没换、backup 说回滚点在哪、
// unit 说服务起来没有——报告与人工回滚都只看这三样。
type UpgradeLocal struct {
	MachineID  string
	Installed  bool
	Changed    bool
	Backup     string
	BinaryPath string
	Unit       string
	Steps      []Step
}

// kv 键（节点与执行机之间的 stdout 契约；增键必须同步 ParseUpgradeLocal 与契约文档）。
const (
	upgradeKeyMachineID  = "machineId"
	upgradeKeyInstalled  = "installed"
	upgradeKeyChanged    = "changed"
	upgradeKeyBackup     = "backup"
	upgradeKeyBinaryPath = "binaryPath"
	upgradeKeyUnit       = "unit"
)

// Text 是 stdout 上的那一份（严格 kv：执行机按它解析，人读的部分在 stderr）。
func (u UpgradeLocal) Text() string {
	backup := u.Backup
	if backup == "" {
		backup = "-"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s=%s\n", upgradeKeyMachineID, u.MachineID)
	fmt.Fprintf(&b, "%s=%t\n", upgradeKeyInstalled, u.Installed)
	fmt.Fprintf(&b, "%s=%t\n", upgradeKeyChanged, u.Changed)
	fmt.Fprintf(&b, "%s=%s\n", upgradeKeyBackup, backup)
	fmt.Fprintf(&b, "%s=%s\n", upgradeKeyBinaryPath, u.BinaryPath)
	fmt.Fprintf(&b, "%s=%s\n", upgradeKeyUnit, u.Unit)
	return b.String()
}

// ParseUpgradeLocal 解析节点侧输出，缺键、多键、值非法都报错（与 ParseProbe 同一条理由：
// 容忍空值会让执行机把"什么都没做"报成"升级成功"）。
func ParseUpgradeLocal(out string) (UpgradeLocal, error) {
	var u UpgradeLocal
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return UpgradeLocal{}, fmt.Errorf("节点侧输出了无法解析的一行 %q：期望 `键=值`（这一般是版本不一致——执行机与节点上的二进制不是同一份）", line)
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if seen[key] {
			return UpgradeLocal{}, fmt.Errorf("节点侧输出里 %q 出现了两次：无法确定该用哪一个", key)
		}
		seen[key] = true
		switch key {
		case upgradeKeyMachineID:
			id, err := identity.CanonicalMachineID(value)
			if err != nil {
				return UpgradeLocal{}, fmt.Errorf("节点侧报的 machine-id 不可用: %w", err)
			}
			u.MachineID = id
		case upgradeKeyInstalled, upgradeKeyChanged:
			b, err := strconv.ParseBool(value)
			if err != nil {
				return UpgradeLocal{}, fmt.Errorf("节点侧 %s 的值 %q 不是布尔：%w", key, value, err)
			}
			if key == upgradeKeyInstalled {
				u.Installed = b
			} else {
				u.Changed = b
			}
		case upgradeKeyBackup:
			if value != "-" {
				u.Backup = value
			}
		case upgradeKeyBinaryPath:
			u.BinaryPath = value
		case upgradeKeyUnit:
			switch value {
			case UnitActive, UnitInactive, UnitAbsent, UnitUnknown:
				u.Unit = value
			default:
				return UpgradeLocal{}, fmt.Errorf("节点侧 %s 的值 %q 不是 %s / %s / %s / %s 之一",
					key, value, UnitActive, UnitInactive, UnitAbsent, UnitUnknown)
			}
		default:
			return UpgradeLocal{}, fmt.Errorf("节点侧输出了未知的键 %q：执行机与节点上的二进制版本不一致（不能忽略它——静默忽略未知键会让“少看了一件事”看起来像“一切正常”）", key)
		}
	}
	for _, k := range []string{upgradeKeyMachineID, upgradeKeyInstalled, upgradeKeyChanged, upgradeKeyBackup, upgradeKeyBinaryPath, upgradeKeyUnit} {
		if !seen[k] {
			return UpgradeLocal{}, fmt.Errorf("节点侧输出里缺 %q：这台机器上的 nodeferry 版本可能比执行机旧", k)
		}
	}
	return u, nil
}

// AgentUpgradeLocal 在节点本机把自己换成 SelfPath 那一份。
func AgentUpgradeLocal(ctx context.Context, opts UpgradeOptions) (*UpgradeLocal, error) {
	run := opts.Runner
	if run == nil {
		run = LocalRunner{}
	}
	res := &UpgradeLocal{}
	root, err := rolecfg.Dir()
	if err != nil {
		return res, err
	}
	res.BinaryPath = opts.BinaryPath
	if res.BinaryPath == "" {
		res.BinaryPath = filepath.Join(root, "bin", systemd.BinaryName)
	}
	unitDir := opts.UnitDir
	if unitDir == "" {
		unitDir = systemd.UnitDir
	}

	// ① 这台机器是谁 + 之前装没装。升级**只换已装的那一份**：对一台全新的机器做"升级"会
	// 悄悄变成安装（没有凭据、没有 agent.yaml），那不是升级的含义，也不该由升级负责。
	paths := opts.Paths
	if paths.MachineIDFile == "" && paths.ProductUUIDFile == "" {
		paths = identity.DefaultPaths()
	}
	machineID, err := paths.ReadMachineID()
	if err != nil {
		return res, err
	}
	res.MachineID = machineID
	res.Installed = fileExists(res.BinaryPath)
	if !res.Installed {
		return res, fmt.Errorf("这台机器上还没有 nodeferry（%s 不存在）：upgrade 只换已装的那一份，"+
			"全新机器用 `agent install --node <地址>`", res.BinaryPath)
	}
	before := unitState(ctx, run, filepath.Join(unitDir, systemd.AgentUnit), systemd.AgentUnit)
	res.Steps = append(res.Steps, Step{Name: "探测现状", State: StepDone,
		Reason: fmt.Sprintf("machine-id %s；已装 %s；单元 %s", shortMachineID(machineID), res.BinaryPath, before)})

	// ② 取新二进制：默认就是"正在跑的这一份"（执行机推过来的）。
	self := opts.SelfPath
	if self == "" {
		exe, err := os.Executable()
		if err != nil {
			return res, fmt.Errorf("取当前二进制路径失败: %w", err)
		}
		self = exe
	}
	changed, err := payload.Install(self, res.BinaryPath)
	if err != nil {
		return res, err
	}
	res.Changed = changed
	if changed {
		res.Backup = res.BinaryPath + payload.BackupSuffix
		res.Steps = append(res.Steps, Step{Name: "替换二进制", State: StepDone,
			Reason: fmt.Sprintf("%s（旧版备份为 %s；回滚是人的决定，工具不自动回滚）", res.BinaryPath, res.Backup)})
	} else {
		// 幂等：内容一致就**不换 inode、不重启服务**——正在跑的 agent 还开着那个文件，
		// 而"重跑一次升级"最常见的原因就是"我不确定它升没升"，此时重启是纯粹的扰动。
		res.Steps = append(res.Steps, Step{Name: "替换二进制", State: StepSkipped,
			Reason: fmt.Sprintf("已是最新（内容一致）：%s", res.BinaryPath)})
	}

	// ③ 服务：换了才重启；没换就只报现状（幂等的另一半）。
	if !changed {
		res.Unit = unitState(ctx, run, filepath.Join(unitDir, systemd.AgentUnit), systemd.AgentUnit)
		return res, nil
	}
	if _, err := serviceRestartLocal(ctx, run, systemd.AgentUnit, opts.Wait); err != nil {
		// 换都换了，服务却没起来：这才是升级真正的失败，而且**不自动回滚**——
		// 旧二进制就在 .bak，回滚是人的决定（设计稿 §6.3）。
		res.Unit = unitState(ctx, run, filepath.Join(unitDir, systemd.AgentUnit), systemd.AgentUnit)
		res.Steps = append(res.Steps, Step{Name: "重启服务", State: StepFailed,
			Reason: fmt.Sprintf("%v；回滚点：%s（cp %s %s）", err, res.Backup, res.Backup, res.BinaryPath)})
		return res, fmt.Errorf("新二进制已就位，但服务没起来：%w（回滚点 %s）", err, res.Backup)
	}
	res.Unit = UnitActive
	res.Steps = append(res.Steps, Step{Name: "重启服务", State: StepDone, Reason: "服务已重启并在跑"})
	return res, nil
}

// ---------------------------------------------------------------------------
// 卸载（节点本机）

// UninstallOptions 是节点本机卸载的输入。
type UninstallOptions struct {
	// Root 覆盖项目根（测试用）；空 = ~/.nodeferry。
	Root    string
	UnitDir string
	Runner  Runner
	Paths   identity.Paths
	Log     *slog.Logger
}

// UninstallLocal 是节点本机的卸载结果。
type UninstallLocal struct {
	MachineID string
	// Changed 是"这次真的删掉了东西"：重复卸载一台干净的机器是 false（那是成功，不是失败）。
	Changed bool
	// RootGone / UnitGone 是**删完之后**的复核结果：卸载报成功却还留着东西，等于没卸。
	RootGone bool
	UnitGone bool
	Steps    []Step
}

const (
	uninstallKeyMachineID = "machineId"
	uninstallKeyChanged   = "changed"
	uninstallKeyRootGone  = "rootGone"
	uninstallKeyUnitGone  = "unitGone"
)

// Text 是 stdout 上的那一份。
func (u UninstallLocal) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s=%s\n", uninstallKeyMachineID, u.MachineID)
	fmt.Fprintf(&b, "%s=%t\n", uninstallKeyChanged, u.Changed)
	fmt.Fprintf(&b, "%s=%t\n", uninstallKeyRootGone, u.RootGone)
	fmt.Fprintf(&b, "%s=%t\n", uninstallKeyUnitGone, u.UnitGone)
	return b.String()
}

// ParseUninstallLocal 解析节点侧输出（同样严格）。
func ParseUninstallLocal(out string) (UninstallLocal, error) {
	var u UninstallLocal
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return UninstallLocal{}, fmt.Errorf("节点侧输出了无法解析的一行 %q：期望 `键=值`（这一般是版本不一致——执行机与节点上的二进制不是同一份）", line)
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if seen[key] {
			return UninstallLocal{}, fmt.Errorf("节点侧输出里 %q 出现了两次：无法确定该用哪一个", key)
		}
		seen[key] = true
		switch key {
		case uninstallKeyMachineID:
			id, err := identity.CanonicalMachineID(value)
			if err != nil {
				return UninstallLocal{}, fmt.Errorf("节点侧报的 machine-id 不可用: %w", err)
			}
			u.MachineID = id
		case uninstallKeyChanged, uninstallKeyRootGone, uninstallKeyUnitGone:
			b, err := strconv.ParseBool(value)
			if err != nil {
				return UninstallLocal{}, fmt.Errorf("节点侧 %s 的值 %q 不是布尔：%w", key, value, err)
			}
			switch key {
			case uninstallKeyChanged:
				u.Changed = b
			case uninstallKeyRootGone:
				u.RootGone = b
			default:
				u.UnitGone = b
			}
		default:
			return UninstallLocal{}, fmt.Errorf("节点侧输出了未知的键 %q：执行机与节点上的二进制版本不一致（不能忽略它——静默忽略未知键会让“少看了一件事”看起来像“一切正常”）", key)
		}
	}
	for _, k := range []string{uninstallKeyMachineID, uninstallKeyChanged, uninstallKeyRootGone, uninstallKeyUnitGone} {
		if !seen[k] {
			return UninstallLocal{}, fmt.Errorf("节点侧输出里缺 %q：这台机器上的 nodeferry 版本可能比执行机旧", k)
		}
	}
	return u, nil
}

// AgentUninstallLocal 在节点本机把 nodeferry 卸干净：停服务 → 删单元 → 清 ~/.nodeferry。
//
// 顺序是有理由的：先停服务再删单元（反过来的话，正在跑的进程会被人当成泄漏的僵尸），
// 最后才删目录（里面有把它自己拉起来的那份二进制）。
func AgentUninstallLocal(ctx context.Context, opts UninstallOptions) (*UninstallLocal, error) {
	run := opts.Runner
	if run == nil {
		run = LocalRunner{}
	}
	res := &UninstallLocal{}
	root := opts.Root
	if root == "" {
		var err error
		root, err = rolecfg.Dir()
		if err != nil {
			return res, err
		}
	}
	unitDir := opts.UnitDir
	if unitDir == "" {
		unitDir = systemd.UnitDir
	}
	unitPath := filepath.Join(unitDir, systemd.AgentUnit)
	paths := opts.Paths
	if paths.MachineIDFile == "" && paths.ProductUUIDFile == "" {
		paths = identity.DefaultPaths()
	}
	machineID, idErr := paths.ReadMachineID()
	if idErr == nil {
		res.MachineID = machineID
	}

	// ① 现状：两样都没有时**不用装作做了事**（幂等：这本来就是"卸干净了"的样子）。
	rootExists := dirExists(root)
	unitExists := fileExists(unitPath)
	if !rootExists && !unitExists {
		res.RootGone, res.UnitGone = true, true
		res.Steps = append(res.Steps, Step{Name: "检查现状", State: StepSkipped,
			Reason: fmt.Sprintf("这台机器上没有 nodeferry 的痕迹（%s 与单元都不在）：不用卸", root)})
		return res, nil
	}
	res.Steps = append(res.Steps, Step{Name: "检查现状", State: StepDone,
		Reason: fmt.Sprintf("目录 %v、单元 %v", rootExists, unitExists)})

	// ② 停服务并删单元。
	//
	// 两种"非零退出"都不是失败：本机没有 systemd（容器/极简系统，单元本来也没法在跑）与单元
	// 不存在（`systemctl` 退 1/4/5）——它们都说明"已经不在跑了"，而卸载该继续做下去。
	systemdOK, systemdWhy := systemdAvailable(ctx, run)
	if systemdOK {
		out, err := run.Run(ctx, systemd.DisableNow(systemd.AgentUnit))
		if err != nil && !unitMissing(err) {
			return res, fmt.Errorf("停用 %s 失败: %w\n%s", systemd.AgentUnit, err, strings.TrimSpace(out))
		}
	}
	res.Changed = true
	if unitExists {
		if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
			return res, fmt.Errorf("删单元文件 %s 失败: %w", unitPath, err)
		}
		reason := unitPath
		if !systemdOK {
			reason = fmt.Sprintf("%s（本机没有可用的 systemd：%s，只删文件）", unitPath, systemdWhy)
		}
		res.Steps = append(res.Steps, Step{Name: "停服务并删单元", State: StepDone, Reason: reason})
	} else {
		res.Steps = append(res.Steps, Step{Name: "停服务并删单元", State: StepDone,
			Reason: "服务已停（单元文件本来就不在）"})
	}
	if !systemdOK {
		res.Steps = append(res.Steps, Step{Name: "重载 systemd", State: StepSkipped,
			Reason: "本机没有可用的 systemd：不用 daemon-reload"})
	} else if _, err := run.Run(ctx, systemd.DaemonReload()); err != nil {
		// daemon-reload 失败不该拦住卸载：单元文件已经没了，重启 systemd 也不会把它变回来。
		res.Steps = append(res.Steps, Step{Name: "重载 systemd", State: StepFailed,
			Reason: fmt.Sprintf("%v（不拦住卸载：单元文件已经删了）", err)})
	} else {
		res.Steps = append(res.Steps, Step{Name: "重载 systemd", State: StepDone, Reason: "daemon-reload"})
	}

	// ③ 清目录：凭据、私钥、配置、二进制都在里面，一次删掉才是"卸干净"。
	if rootExists {
		if err := os.RemoveAll(root); err != nil {
			return res, fmt.Errorf("清 %s 失败: %w（服务已经停了，请手工删掉它）", root, err)
		}
		res.Steps = append(res.Steps, Step{Name: "清理项目根", State: StepDone, Reason: root})
	} else {
		res.Steps = append(res.Steps, Step{Name: "清理项目根", State: StepSkipped, Reason: root + " 本来就不在"})
	}

	// ④ 复核：报"卸干净了"之前先看一眼。删不掉才是它该说的话。
	res.RootGone = !dirExists(root)
	res.UnitGone = !fileExists(unitPath)
	if !res.RootGone || !res.UnitGone {
		return res, errors.New("卸载后复核没通过：目录或单元还在（上面的步骤里有失败项）")
	}
	res.Steps = append(res.Steps, Step{Name: "复核", State: StepDone, Reason: "目录与单元都已不在"})
	return res, nil
}

// unitMissing 判一次 systemctl 失败是否只是"这个单元不存在/没在跑"。
func unitMissing(err error) bool {
	switch exitCode(err) {
	case 1, 4, 5:
		// 1 = 单元没在跑 / 5 = 没被 systemd 加载 / 4 = 没有这个单元：三种都说明"已经不在跑了"。
		return true
	}
	return false
}

// dirExists 报目录在不在（与 fileExists 分开：文件与目录是两件事，混用会让"权限不足"看起来像"不存在"）。
func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}
