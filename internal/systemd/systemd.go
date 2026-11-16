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
const hubUnitTemplate = `# nodeferry hub 的 systemd 单元（执行机生产形态；由 nodeferry hub init 成文并安装）
#
# 为什么必须写 Environment=HOME=：两台机器的配置固定从 ~/.nodeferry/ 找（internal/rolecfg 的落点
# 常量），而 systemd 交给进程的 HOME 未必是运行用户的家目录——真机 2026-11-14 踩过：单元里不写它，
# nodeferry.yaml 与凭据一个都找不到。
#
# 日志：日常运维看 ~/.nodeferry/logs/hub-YYYY-MM-DD.log（nodeferry service logs 读的就是它）。
# 这里刻意不设 StandardOutput：stderr 仍进 journal，作为启动失败（配置坏、端口占用）时的兜底出口。
#
# hub **不需要 root**：配置校验阶段就会拒绝特权端口（<1024）与其余端口禁区。以 root 跑是
# **目录约定**（/root/.nodeferry）；换成别的用户时，HOME 与 ExecStart 的路径由 hub init 一起改。
[Unit]
Description=nodeferry hub（执行机上的唯一调度者：本机提交面 unix socket + 节点面 mTLS）
Documentation=https://github.com/scclabs/nodeferry/blob/main/docs/runbook.md
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=HOME=%s
ExecStart=%s hub serve
Restart=always
# 5 秒而不是 2 秒：socket 被占用时 hub 会拒绝启动（就是"已经有一个 hub 在跑"的判据），
# 配上 Restart=always 会变成每 2 秒一次的抢跑；拉长间隔后，systemd 的启动限流会把它
# 停在 failed 上——那正是"配置错了要人来看"的状态，而不是安静地空转。
RestartSec=5
# 收到 SIGTERM 会温和收尾：在途 RPC 最多等几秒，然后强停并删掉 socket。
# 上限给足，避免 systemd 在收尾中间 SIGKILL——那会留下一个谁也连不上的 socket 文件。
TimeoutStopSec=30
KillSignal=SIGTERM
# 一个 hub 同时持有全部节点的 mTLS 连接与心跳（几百台的量级）。
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
`

// agentUnitTemplate 是 agent 单元的唯一实现（此前那份 deploy/systemd/nodeferry-agent.service 已在 P6 删除）；关键差异是 TimeoutStopSec=600
// 与刻意不设 UMask，理由见下面两处注释。
const agentUnitTemplate = `# nodeferry agent 的 systemd 单元（节点生产形态；由 nodeferry agent install 成文并安装）
#
# 为什么必须写 Environment=HOME=：agent.yaml 与状态、PKI 目录都按 ~/.nodeferry/ 找
# （internal/rolecfg 的落点常量），而 systemd 交给进程的 HOME 未必是运行用户的家目录。
#
# agent 必须以 root 跑：它要写 /etc/kubernetes 与 /etc/containerd、重启 containerd、停/起 kubelet
# （那是"换掉节点集群身份"这件事本身要求的，不是 nodeferry 多要了权限）。
#
# 刻意**不给** kubelet.service / containerd.service 写 After=/Wants=/Requires=：agent 的工作
# 就是停 kubelet、重启 containerd，加一条依赖关系等于让 systemd 与 agent 互相拉扯。
[Unit]
Description=nodeferry agent（节点侧执行器：只出站 mTLS，不监听任何端口）
Documentation=https://github.com/scclabs/nodeferry/blob/main/docs/runbook.md
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=HOME=%s
ExecStart=%s agent run
Restart=always
RestartSec=5
# **本单元最要紧的一行**：agent 收到 SIGTERM 会让手上的动作跑到收尾（不再接新动作），
# 而 ` + "`join`" + ` 里 kubeadm 会在发现阶段自己重试，最坏 300 秒整才返回。半途被 SIGKILL 的后果是
# "旧身份已删、join 没完成"的中间态，只能人工救。systemd 默认 90 秒会在窗口中间动手，
# 所以这里必须比最坏动作更长（300 秒发现阶段 + 收尾余量）。
TimeoutStopSec=600
KillSignal=SIGTERM
# 日志：日常运维看 ~/.nodeferry/logs/agent-YYYY-MM-DD.log；stderr 仍进 journal 作为启动兜底（同 hub 单元）。
# 动作会起 kubeadm / containerd / nginx-proxy 等子进程，句柄上限给足。
LimitNOFILE=65536
# 刻意**不设** UMask：动作写入的每个文件权限都由代码显式指定（join 凭据与日志 0600、CA 0644…），
# 代码甚至会在写完后自查 join-spec.json 必须是 0600。用一个更严的 umask"顺手加固"，只会让
# kubeadm/kubelet 生成的文件带上没验过的权限——那类问题要到集群起来之后才炸。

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
