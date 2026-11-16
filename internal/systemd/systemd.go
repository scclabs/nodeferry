// Package systemd 是 nodeferry 两份 systemd 单元的**唯一成文处**，外加 systemctl / journalctl 的
// 命令拼装。
//
// 为什么单元文本住在二进制里（而不是像原来那样放在 deploy/systemd/ 由脚本安装；那套脚本在 P6 删掉了）：
// 脚本安装单元是"第二份实现"的典型形态（设计稿 §6.1 要求只有一条路径），而单元里的路径
// 本来就必须跟着实际的项目根走——由二进制自己成文，就不存在"脚本改写的单元"与"模板单元"
// 两份文本谁是真的这种问题。
//
// 本包**只拼命令、不执行**：同一份 argv 在本地由 exec 跑（执行机上的 hub），在节点上经 SSH 跑
// （设计稿 §7.1）。执行与传输是 internal/lifecycle 的事。
package systemd

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// HubUnit 是执行机上 hub 的单元名。
	HubUnit = "nodeferry-hub.service"
	// AgentUnit 是节点上 agent 的单元名。
	AgentUnit = "nodeferry-agent.service"
	// UnitDir 是 systemd 单元目录（节点与执行机同一条路径：两边都是 systemd 主机）。
	UnitDir = "/etc/systemd/system"
	// BinaryName 是项目约定：二进制固定叫 nodeferry，装在 <项目根>/bin/ 下。
	BinaryName = "nodeferry"
	// BackupSuffix 是升级时旧二进制的备份后缀（沿用 install.sh 的先例）。
	BackupSuffix = ".bak"
)

// UnitOptions 是成文一份单元所需的两项。
type UnitOptions struct {
	// Home 是运行用户的家目录：单元必须显式写 Environment=HOME=，
	// 否则 systemd 交给进程的 HOME 未必是运行用户的家目录，配置文件一个都找不到。
	Home string
	// Binary 是二进制的绝对路径（约定 <Home>/.nodeferry/bin/nodeferry）。
	Binary string
}

func (o UnitOptions) validate(unit string) error {
	if !filepath.IsAbs(o.Home) {
		return fmt.Errorf("HOME in the %s unit must be an absolute path (currently %q): systemd's working directory differs from an interactive terminal, so a relative path has no defined meaning", unit, o.Home)
	}
	if !filepath.IsAbs(o.Binary) {
		return fmt.Errorf("the binary path in the %s unit must be an absolute path (currently %q)", unit, o.Binary)
	}
	return nil
}

// RenderHub 成文 hub 的单元。
func RenderHub(o UnitOptions) (string, error) {
	if err := o.validate(HubUnit); err != nil {
		return "", err
	}
	return fmt.Sprintf(hubUnitTemplate, o.Home, o.Binary), nil
}

// RenderAgent 成文 agent 的单元。
func RenderAgent(o UnitOptions) (string, error) {
	if err := o.validate(AgentUnit); err != nil {
		return "", err
	}
	return fmt.Sprintf(agentUnitTemplate, o.Home, o.Binary), nil
}

// hubUnitTemplate 是 hub 单元的唯一实现（此前那份 deploy/systemd/nodeferry-hub.service 已在 P6 删除）；
// 注释留在这里是因为每条都是真机踩出来的，不是装饰。
const hubUnitTemplate = `# nodeferry hub systemd unit (production form on the execution machine; written and installed by nodeferry hub init)
#
# Why Environment=HOME= is required: both machines look up their config under ~/.nodeferry/ (the location constant in internal/rolecfg),
# but the HOME systemd hands the process is not necessarily the running user's home directory. Hit on a real machine on 2026-11-14: without it in the unit,
# nodeferry.yaml and the credentials are not found at all.
#
# Logs: for day-to-day operations, see ~/.nodeferry/logs/hub-YYYY-MM-DD.log (this is what nodeferry service logs reads).
# StandardOutput is deliberately not set here: stderr still goes to the journal, as the fallback when startup fails (bad config, port in use).
#
# The hub **does not need root**: config validation already rejects privileged ports (<1024) and other forbidden ports. Running as root is
# a **directory convention** (/root/.nodeferry); when switching to another user, hub init updates the HOME and ExecStart paths together.
[Unit]
Description=nodeferry hub (the sole scheduler on the execution machine: local submission unix socket + node-facing mTLS)
Documentation=https://github.com/scclabs/nodeferry/blob/main/docs/runbook.md
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=HOME=%s
ExecStart=%s hub serve
Restart=always
# 5 seconds rather than 2: when the socket is in use, the hub refuses to start (this is the "a hub is already running" check),
# combined with Restart=always it would become a race every 2 seconds; with a longer interval, systemd's start rate limiting will keep it
# stuck in failed, which is exactly the state for "config is wrong, a human should look", rather than quietly spinning.
RestartSec=5
# On SIGTERM it shuts down gently: in-flight RPCs get up to a few seconds, then it force-stops and removes the socket.
# The limit is generous to keep systemd from sending SIGKILL mid-shutdown, which would leave a socket file nobody can connect to.
TimeoutStopSec=30
KillSignal=SIGTERM
# One hub holds the mTLS connections and heartbeats of all nodes at once (on the order of hundreds of machines).
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
`

// agentUnitTemplate 是 agent 单元的唯一实现（此前那份 deploy/systemd/nodeferry-agent.service 已在 P6 删除）；关键差异是 TimeoutStopSec=600
// 与刻意不设 UMask，理由见下面两处注释。
const agentUnitTemplate = `# nodeferry agent systemd unit (production form on a node; written and installed by nodeferry agent install)
#
# Why Environment=HOME= is required: agent.yaml, state and the PKI directory are all looked up under ~/.nodeferry/
# (the location constant in internal/rolecfg), but the HOME systemd hands the process is not necessarily the running user's home directory.
#
# The agent must run as root: it writes /etc/kubernetes and /etc/containerd, restarts containerd, and stops/starts kubelet
# (this is what "replacing the node's cluster identity" itself requires; nodeferry is not asking for extra privileges).
#
# Deliberately **no** After=/Wants=/Requires= for kubelet.service / containerd.service: the agent's job
# is to stop kubelet and restart containerd; adding a dependency would make systemd and the agent pull against each other.
[Unit]
Description=nodeferry agent (node-side executor: outbound mTLS only, listens on no ports)
Documentation=https://github.com/scclabs/nodeferry/blob/main/docs/runbook.md
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=HOME=%s
ExecStart=%s agent run
Restart=always
RestartSec=5
# **The most important line in this unit**: on SIGTERM the agent lets in-hand actions run to completion (no new actions accepted),
# and during ` + "`join`" + ` kubeadm retries on its own during discovery, returning at worst after a full 300 seconds. Being SIGKILLed midway leads to
# an intermediate state of "old identity deleted, join not finished" that only a human can recover. systemd's default of 90 seconds would act mid-window,
# so the timeout here must exceed the worst-case action (300-second discovery phase + shutdown margin).
TimeoutStopSec=600
KillSignal=SIGTERM
# Logs: for day-to-day operations, see ~/.nodeferry/logs/agent-YYYY-MM-DD.log; stderr still goes to the journal as the startup fallback (same as the hub unit).
# Actions spawn child processes such as kubeadm / containerd / nginx-proxy, so the file-handle limit is generous.
LimitNOFILE=65536
# Deliberately **no** UMask: the code explicitly sets the permissions of every file the actions write (join credentials and logs 0600, CA 0644, ...),
# and the code even self-checks after writing that join-spec.json must be 0600. A stricter umask "hardening" would only make
# the files generated by kubeadm/kubelet carry unverified permissions, and that kind of problem only blows up after the cluster is up.

[Install]
WantedBy=multi-user.target
`

// UnitPath 返回单元的落点。
func UnitPath(unit string) string { return filepath.Join(UnitDir, unit) }

// DaemonReload 重读单元文件。
//
// **不接单元名**：`systemctl daemon-reload kubelet` 会被 systemd 判为 "Too many arguments."，
// 这条在真机上踩过（internal/agent/actions/join.go 有同一条注释）。
func DaemonReload() []string { return []string{"systemctl", "daemon-reload"} }

func Enable(unit string) []string     { return []string{"systemctl", "enable", unit} }
func DisableNow(unit string) []string { return []string{"systemctl", "disable", "--now", unit} }
func Start(unit string) []string      { return []string{"systemctl", "start", unit} }
func Restart(unit string) []string    { return []string{"systemctl", "restart", unit} }
func Stop(unit string) []string       { return []string{"systemctl", "stop", unit} }
func IsActive(unit string) []string   { return []string{"systemctl", "is-active", unit} }
func IsEnabled(unit string) []string  { return []string{"systemctl", "is-enabled", unit} }
func Status(unit string) []string {
	return []string{"systemctl", "status", "--no-pager", "--full", unit}
}

// Journal 取单元最近 lines 行日志；lines <= 0 时取默认 50 行。
//
// 这是 systemd 自己的输出（启动失败、崩溃），与运行日志文件互补：运行日志见 logs/ 目录（TailFile）。
func Journal(unit string, lines int) []string {
	if lines <= 0 {
		lines = 50
	}
	return []string{"journalctl", "-u", unit, "-n", strconv.Itoa(lines), "--no-pager"}
}

// TailFile 取文件最近 lines 行。用 tail 而不是 Go 直接读：本函数的 argv 同样要经 SSH 在节点上执行。
func TailFile(path string, lines int) []string {
	if lines <= 0 {
		lines = 50
	}
	return []string{"tail", "-n", strconv.Itoa(lines), path}
}

// UnitNameFromPath 从单元文件路径取单元名（安装后的回显与排障提示里用）。
func UnitNameFromPath(path string) string { return strings.TrimSpace(filepath.Base(path)) }
