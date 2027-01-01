// Package notify 把"批次切换结束"这件事发给群机器人（企业微信、飞书）。
//
// 契约见 docs/contracts/contract-notify.md。事件先落盘、再异步投递（至少一次）；
// 本包不依赖 hub：事件内容由 hub 装配后交进来。
package notify

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

// Result 是一台节点在本批次里的结局。
type Result string

const (
	// Switched：本批次执行了 join 且通过验收。
	Switched Result = "switched"
	// Unchanged：本来就在目标集群，只做了验收。
	Unchanged Result = "unchanged"
	Failed    Result = "failed"
	Skipped   Result = "skipped"
	Unknown   Result = "unknown"
)

const (
	TriggerManual    = "manual"
	TriggerScheduler = "scheduler"
)

// Node 是事件里的一台节点。
type Node struct {
	Name   string `json:"name"`
	Result Result `json:"result"`
	Reason string `json:"reason,omitempty"`
}

// Batch 是装配事件的输入。
type Batch struct {
	ID      string `json:"batchId"`
	Trigger string `json:"trigger,omitempty"`
	From    string `json:"from"`
	To      string `json:"to"`
	Nodes   []Node `json:"nodes"`
}

// Event 是一条批次结束事件，也是落盘格式。
type Event struct {
	ID   string    `json:"id"`
	Time time.Time `json:"time"`
	Batch
	// Test 标记 `nodeferry notify test` 发的测试事件：渲染成独立文案，不落盘。
	Test bool `json:"test,omitempty"`
}

// NewTestEvent 装配一条通道测试事件。
func NewTestEvent(at time.Time) Event {
	e := NewEvent(at, Batch{})
	e.Test = true
	return e
}

// NewEvent 装配事件；ID 随机生成，重试时不变。
func NewEvent(at time.Time, b Batch) Event {
	var raw [16]byte
	_, _ = rand.Read(raw[:]) // crypto/rand.Read 不返回错误（Go 1.24+）
	return Event{ID: hex.EncodeToString(raw[:]), Time: at, Batch: b}
}

// Count 返回某种结局的台数。
func (e Event) Count(r Result) int {
	n := 0
	for _, node := range e.Nodes {
		if node.Result == r {
			n++
		}
	}
	return n
}

// Notable 报告这条事件是否值得发：全部节点都没有变化时不发。
func (e Event) Notable() bool {
	return len(e.Nodes) > e.Count(Unchanged)
}
