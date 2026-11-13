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
	ToolsDir string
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
