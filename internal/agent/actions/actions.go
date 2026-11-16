// Package actions 是 agent 侧的六个动作实现：facts / prep / cutover / join / verify / reset。
//
// 为什么单独一个包：这六个动作是**真的会改节点**的代码。与传输、身份、心跳分开之后，
// review 时一眼能看出"哪些代码会动节点"，单测也能在一棵临时目录 + 一串假命令上跑完整流程。
//
// 每个动作都是普通函数（Deps 进、结果出），不碰 gRPC、不读环境变量、不打日志：
// 参数解码与结果编码由 contract 层负责（internal/contract/codec.go），这里只回答
// "节点上究竟做了什么"。动作的串行、幂等账、失败表达在 internal/contract 的动作流里。
package actions

import (
	"context"
	"os"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/nodeio"
)

// Deps 是动作的外部依赖。字段刻意少：动作需要的东西要么在这里，要么就是节点本地状态。
type Deps struct {
	// Node 是节点环境：读 + 写 + 跑命令共用同一套根前缀与命令注入，
	// 所以测试里动作与采集看到的是同一棵（临时）树。
	Node *nodeio.Env
	// Host 是报告里代表本节点的标识（IP 或名字），进 Facts.Host，也用于错误信息定位是哪台节点。
	Host string
	// ToolsDir 是**已展开**的节点工作目录（配置里的 `~` 由角色配置层展开）。
	// 它只放 staging、窗口内的 join 凭据等**工作文件**；日志不在这里（见 LogsDir）。
	ToolsDir string
	// LogsDir 是**已展开**的节点日志目录（运维约定：<~/.nodeferry>/logs，所有日志统一落在这里）。
	// join 的 kubeadm 原文日志写在这里；为空时 join 退回到 ToolsDir/logs（仅供不关心日志位置的测试）。
	LogsDir string
	// Logf 是可选的过程日志（nil 表示不打）。动作只报结果，这一格专给"会安静很久的一步"用：
	// kubeadm join 可能几十秒到几分钟没有输出（2026-11-14 真机：token 被回收后 kubeadm 每 5 秒
	// 重试一次），而带外通道上的运维看不到任何东西，无法区分"在跑"与"挂死"。
	// 它只用来解释"正在做什么、为什么慢"，不用来表达成败——成败在返回值里。
	Logf func(format string, args ...any)
}

// Facts 采集本节点事实（白名单第 1 个动作）。
//
// 它是六个动作里唯一只读、无副作用的一个：hub 拿这批字段在本机算归属判定、门禁与迁移计划，
// agent 不报结论、只报事实（动作契约 §1）。
//
// 采集失败只有一种情况会返回错误——"文件在、但不是合法 PEM"这类真异常；"文件不在"是正常
// 状态，留空由 hub 判 FAIL。所以这里不做任何"缺了就报错"的补刀。
func Facts(ctx context.Context, d Deps) (nodefacts.Facts, error) {
	return nodefacts.CollectFacts(ctx, d.Node.Env, nodefacts.Options{
		Host:     d.Host,
		ToolsDir: d.ToolsDir,
	})
}

// ---- 判据共用的小工具 ----
//
// 下面三条被判据层共用，而且曾经在多个动作文件里各写过一份（join/verify 的指纹归一、
// reset/verify 的截断与列表显示、prep/reset 的权限位读取）。判据的形态规则只许有一份：
// 两份实现哪怕只差一个字符，同一个节点也会在两个动作里得到不同结论——契约 §5 记的就是
// 这个教训。指纹归一化放在 nodefacts（算法与形态同源），其余三条放这里。

// snippet 把多行输出压成一行并截断，给错误与 Detail 留一段"现场"而不刷屏。
func snippet(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

// orNone 把空列表显示成"无"，避免 Detail 里出现尾随的空白说明。
func orNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

// fileModeOf 取节点上某文件**已有**的权限位，取不到时退回 fallback。
//
// 为什么要保留原权限位：要改写的是系统文件（/etc/fstab、/etc/hosts、静态 Pod 清单），
// 它们的权限由发行版与 kubelet 决定；一把梭 0644 可能把 kubelet 读不到，或把本该受限的
// 文件放开。fallback 只在"文件还不存在"时用。取权限位必须打真实文件系统，所以这里显式
// 调一次 deps.Node.Path（nodeio 的方法收的是节点内路径，自己会套根前缀）。
func fileModeOf(d Deps, path string, fallback os.FileMode) os.FileMode {
	if st, err := os.Stat(d.Node.Path(path)); err == nil {
		return st.Mode().Perm()
	}
	return fallback
}
