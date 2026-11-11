package move

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestReportOutcomesAreDisjoint 锁定报告的核心契约：四种结果互斥且穷尽，
// 且"没执行"绝不能被折算成"失败"——合并会让成功率分母与熔断计数同时出错。
func TestReportOutcomesAreDisjoint(t *testing.T) {
	cases := []struct {
		name        string
		item        BatchItem
		wantOutcome string
		wantSkip    string
	}{
		{
			name:        "执行成功",
			item:        BatchItem{Node: "a", Result: &Result{Path: PathSource, NodeName: "a"}},
			wantOutcome: OutcomeOK,
		},
		{
			name:        "已在目标集群只做验收也算成功",
			item:        BatchItem{Node: "a", Result: &Result{Path: PathVerifyOnly, NodeName: "a"}},
			wantOutcome: OutcomeOK,
		},
		{
			name:        "预检通过",
			item:        BatchItem{Node: "a", Result: &Result{Path: PathSource, Planned: true}},
			wantOutcome: OutcomePlanned,
		},
		{
			name:        "真实失败",
			item:        BatchItem{Node: "a", Result: &Result{Path: PathSource, FailedAt: "join"}, Err: errors.New("boom")},
			wantOutcome: OutcomeFailed,
		},
		{
			name:        "预检失败也是失败（不能因为它是计划就当成 planned）",
			item:        BatchItem{Node: "a", Result: &Result{Path: PathSource, Planned: true, FailedAt: "preflight"}, Err: errors.New("gate")},
			wantOutcome: OutcomeFailed,
		},
		{
			name:        "节点忙是跳过不是失败",
			item:        BatchItem{Node: "a", Err: ErrNodeBusy, Skipped: true, SkipReason: SkipBusy},
			wantOutcome: OutcomeSkipped,
			wantSkip:    string(SkipBusy),
		},
		{
			name:        "批次锁被占是跳过",
			item:        BatchItem{Node: "a", Err: ErrBatchBusy, Skipped: true, SkipReason: SkipBatchLocked},
			wantOutcome: OutcomeSkipped,
			wantSkip:    string(SkipBatchLocked),
		},
		{
			name:        "整批中断是跳过",
			item:        BatchItem{Node: "a", Skipped: true, SkipReason: SkipInterrupted},
			wantOutcome: OutcomeSkipped,
			wantSkip:    string(SkipInterrupted),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := itemFrom(c.item)
			if got.Outcome != c.wantOutcome {
				t.Fatalf("outcome = %q，期望 %q（%+v）", got.Outcome, c.wantOutcome, got)
			}
			if got.SkipReason != c.wantSkip {
				t.Fatalf("skipReason = %q，期望 %q", got.SkipReason, c.wantSkip)
			}
			// 跳过项绝不能带错误文本：带了就说明有人会把它当失败读。
			if got.Outcome == OutcomeSkipped && got.Error != "" {
				t.Fatalf("跳过项不该带 error 字段: %q", got.Error)
			}
		})
	}
}

// TestReportEffectiveExitCode 锁定报告与进程退出码同源：
// 有失败退 1（失败优先于跳过），只有跳过退 3，全成功退 0。
func TestReportEffectiveExitCode(t *testing.T) {
	cases := []struct {
		name  string
		items []BatchItem
		want  int
	}{
		{"全成功", []BatchItem{{Node: "a", Result: &Result{Path: PathSource}}}, 0},
		{"只有跳过", []BatchItem{{Node: "a", Skipped: true, SkipReason: SkipBusy}}, 3},
		{"只有失败", []BatchItem{{Node: "a", Err: errors.New("x")}}, 1},
		{
			name: "失败与跳过混合时失败优先",
			items: []BatchItem{
				{Node: "a", Err: errors.New("x")},
				{Node: "b", Skipped: true, SkipReason: SkipBusy},
			},
			want: 1,
		},
		{"中途中断（后面的没执行）算跳过", []BatchItem{
			{Node: "a", Result: &Result{Path: PathSource}},
			{Node: "b", Skipped: true, SkipReason: SkipInterrupted},
		}, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rep := &Report{}
			rep.AddItems(c.items)
			if got := rep.EffectiveExitCode(); got != c.want {
				t.Fatalf("EffectiveExitCode() = %d，期望 %d", got, c.want)
			}
			// SetExitCode 记录的就是同一个值：报告自洽，消费方不必猜。
			rep.SetExitCode(rep.EffectiveExitCode())
			if rep.ExitCode != c.want {
				t.Fatalf("ExitCode = %d，期望 %d", rep.ExitCode, c.want)
			}
		})
	}
}

// TestReportSummaryCounts 锁定汇总口径：跳过单独计数，不并进 failed。
func TestReportSummaryCounts(t *testing.T) {
	rep := &Report{}
	rep.AddItems([]BatchItem{
		{Node: "ok", Result: &Result{Path: PathSource}},
		{Node: "plan", Result: &Result{Path: PathSource, Planned: true}},
		{Node: "fail", Err: errors.New("x")},
		{Node: "busy", Skipped: true, SkipReason: SkipBusy},
		{Node: "locked", Skipped: true, SkipReason: SkipBatchLocked},
	})
	got := rep.Summary
	want := Summary{Total: 5, OK: 1, Failed: 1, Skipped: 2, Planned: 1}
	if got.Total != want.Total || got.OK != want.OK || got.Failed != want.Failed ||
		got.Skipped != want.Skipped || got.Planned != want.Planned {
		t.Fatalf("汇总 = %+v，期望 %+v", got, want)
	}
	if rep.Summary.Total != got.OK+got.Failed+got.Skipped+got.Planned {
		t.Fatal("四种结果之和应当等于 total（互斥且穷尽）")
	}
}

// TestReportLimboIsExplicit 锁定 limbo 判据真的进了报告：
// "失败发生在破坏性步骤之后"与"搬了一半"必须能区分——它决定人该重跑验收还是反向搬。
func TestReportLimboIsExplicit(t *testing.T) {
	// 有源路径的破坏性步骤是 cutover + join；在 verify 失败即"搬迁动作已走完"。
	after := itemFrom(BatchItem{Node: "a", Err: errors.New("x"),
		Result: &Result{Path: PathSource, FailedAt: "verify"}})
	if !after.MigrationDone {
		t.Fatalf("破坏性步骤之后失败应当标 migrationDone，实际 %+v", after)
	}
	mid := itemFrom(BatchItem{Node: "a", Err: errors.New("x"),
		Result: &Result{Path: PathSource, FailedAt: "cutover"}})
	if mid.MigrationDone {
		t.Fatalf("cutover 中途失败不能被标成 migrationDone，实际 %+v", mid)
	}
	// verify-only 没有破坏性步骤，因此恒为 false（不是"已完成"）。
	vo := itemFrom(BatchItem{Node: "a", Err: errors.New("x"),
		Result: &Result{Path: PathVerifyOnly, FailedAt: "verify"}})
	if vo.MigrationDone {
		t.Fatalf("verify-only 没有破坏性步骤，migrationDone 应为 false，实际 %+v", vo)
	}
}

// TestReportJSONIsStableAndParsable 锁定报告是对外契约：字段名固定、能被标准 JSON 解析。
// 消费方（ferryctl / jq / 告警）按这些字段名取值，改名就是破坏性变更。
func TestReportJSONIsStableAndParsable(t *testing.T) {
	rep := NewReport(ReportKindApply, "9.9.9", "cluster-b", false, time.Now())
	rep.AddItems([]BatchItem{
		{Node: "192.0.2.54", Result: &Result{Path: PathSource, NodeName: "cn-1", NodeIP: "192.0.2.54"}, Elapsed: 1500 * time.Millisecond},
		{Node: "192.0.2.55", Skipped: true, SkipReason: SkipBusy, Err: ErrNodeBusy},
	})
	rep.BatchLockFile = "/var/lock/nodeferry.lock"
	rep.SetExitCode(rep.EffectiveExitCode())

	var buf bytes.Buffer
	if err := rep.WriteJSONTo(&buf); err != nil {
		t.Fatal(err)
	}

	// 必须能被标准解析器读回（不是"看起来像 JSON"）。
	var raw map[string]any
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatalf("报告不是合法 JSON: %v\n%s", err, buf.String())
	}
	for _, k := range []string{"schema", "tool", "version", "kind", "startedAt", "exitCode", "summary", "items"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("报告缺少顶层字段 %q", k)
		}
	}
	if raw["schema"] != ReportSchema {
		t.Errorf("schema = %v，期望 %v", raw["schema"], ReportSchema)
	}
	if raw["exitCode"].(float64) != 3 {
		t.Errorf("exitCode = %v，期望 3（有一台跳过）", raw["exitCode"])
	}

	// 逐项字段名固定。
	items := raw["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items 应当有 2 项，实际 %d", len(items))
	}
	first := items[0].(map[string]any)
	for _, k := range []string{"node", "nodeIP", "path", "outcome", "plan", "migrationDone", "elapsedMs"} {
		if _, ok := first[k]; !ok {
			t.Errorf("第一项缺少字段 %q: %+v", k, first)
		}
	}
	if first["outcome"] != OutcomeOK {
		t.Errorf("第一项 outcome = %v，期望 %v", first["outcome"], OutcomeOK)
	}
	second := items[1].(map[string]any)
	if second["outcome"] != OutcomeSkipped || second["skipReason"] != string(SkipBusy) {
		t.Errorf("第二项应当是 skipped/busy，实际 %+v", second)
	}
	if _, ok := second["error"]; ok {
		t.Errorf("跳过项不该有 error 字段: %+v", second)
	}

	summary := raw["summary"].(map[string]any)
	if summary["total"].(float64) != 2 || summary["ok"].(float64) != 1 || summary["skipped"].(float64) != 1 {
		t.Errorf("summary = %+v，期望 total=2 ok=1 skipped=1", summary)
	}
}

// TestReportStatusShape 锁定只读现状报告用 nodes 而不是 items，且不带执行语义字段。
func TestReportStatusShape(t *testing.T) {
	rep := NewReport(ReportKindStatus, "9.9.9", "", false, time.Now())
	rep.AddNodes([]NodeStatus{{
		NodeName: "cn-1", NodeIP: "192.0.2.54", CollectedAt: time.Now(),
		Cluster: "cluster-a", ClusterKind: "member", Notes: []string{"事实一"},
	}})
	rep.AddNodeError("cn-2", errors.New("连不上"))

	var buf bytes.Buffer
	if err := rep.WriteJSONTo(&buf); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["kind"] != ReportKindStatus {
		t.Errorf("kind = %v，期望 %v", raw["kind"], ReportKindStatus)
	}
	if _, ok := raw["nodes"]; !ok {
		t.Error("status 报告应当有 nodes 字段")
	}
	if _, ok := raw["items"]; ok {
		t.Error("status 报告不该有 items 字段")
	}
	nodes := raw["nodes"].([]any)
	if len(nodes) != 2 {
		t.Fatalf("nodes 应当有 2 项，实际 %d", len(nodes))
	}
	// 采集失败的节点也要出现在报告里（有 node 与 error），否则"少了一台"看不出来。
	second := nodes[1].(map[string]any)
	if second["node"] != "cn-2" || second["error"] == nil {
		t.Errorf("采集失败的节点应当带 error 出现，实际 %+v", second)
	}
	if rep.Summary.Total != 2 {
		t.Errorf("summary.total = %d，期望 2", rep.Summary.Total)
	}
}

// TestEntryFromCarriesFactsStructurally 锁定 A4 的核心承诺：
// 现状查询的事实必须是**可逐字段读**的，而不是只能从 notes 里抠字符串。
//
// 这条测试的价值在于它同时钉住了两件事：字段有没有映射过去，
// 以及 hasLocalProxy 与 proxyUpstreams 的语义配对（控制面的 upstream 为空是正常的）。
func TestEntryFromCarriesFactsStructurally(t *testing.T) {
	st := NodeStatus{
		NodeName: "cn-192-168-3-50", NodeIP: "192.0.2.50", CollectedAt: time.Now(),
		Cluster: "cluster-b", ClusterKind: "member",
		Health: []string{"cilium-agent 未就绪"},
		Notes:  []string{"kubelet=active containerd=v2.3.5"},
	}
	st.Facts.CAFingerprint = "2a1b3c4d"
	st.Facts.KubeletState = "active"
	st.Facts.KubeletConf = true
	st.Facts.BootstrapKubeletConf = true
	st.Facts.ClientCertCN = "system:node:cn-192-168-3-50"
	st.Facts.CertDaysLeft = 339
	st.Facts.ProxyUpstreams = []string{"192.0.2.31", "192.0.2.32", "192.0.2.33"}
	st.Facts.KubeletServer = "https://localhost:6443"
	st.Facts.KubeletVersion = "v1.36.4"
	st.Facts.ContainerdVersion = "2.3.5"
	st.Facts.GPU.Devices = 0
	st.Facts.Env.ProxyManifest = true

	e := EntryFrom(st)
	if e.Cluster != "cluster-b" || e.ClusterKind != "member" {
		t.Errorf("归属没带过去: %+v", e)
	}
	if e.CAFingerprint != "2a1b3c4d" {
		t.Errorf("caFingerprint = %q", e.CAFingerprint)
	}
	if e.KubeletState != "active" || !e.KubeletConf || !e.BootstrapKubeletConf {
		t.Errorf("身份完整度没带过去: %+v", e)
	}
	if e.ClientCertCN == "" || e.CertDaysLeft != 339 {
		t.Errorf("证书事实没带过去: cn=%q days=%d", e.ClientCertCN, e.CertDaysLeft)
	}
	if !e.HasLocalProxy || len(e.ProxyUpstreams) != 3 || e.KubeletServer != "https://localhost:6443" {
		t.Errorf("代理事实没带过去: %+v", e)
	}
	if e.KubeletVersion != "v1.36.4" || e.ContainerdVersion != "2.3.5" {
		t.Errorf("版本事实没带过去: %+v", e)
	}
	if len(e.Health) != 1 || len(e.Notes) != 1 {
		t.Errorf("人读字段丢失: health=%v notes=%v", e.Health, e.Notes)
	}
}

// TestEntryFromDistinguishesProxyNotNeededFromProxyBroken 是这条契约最容易读错的地方：
// 控制面与坏掉的计算节点，proxyUpstreams 都是空的。只有 hasLocalProxy 能把两者分开。
func TestEntryFromDistinguishesProxyNotNeededFromProxyBroken(t *testing.T) {
	cp := NodeStatus{NodeName: "cp", NodeIP: "192.0.2.21"}
	cp.Facts.Env.ProxyManifest = false // 控制面：本来就不该有代理
	cp.Facts.ProxyUpstreams = nil

	worker := NodeStatus{NodeName: "worker", NodeIP: "192.0.2.50"}
	worker.Facts.Env.ProxyManifest = true // 计算节点：该有代理，但 upstream 读不出来
	worker.Facts.ProxyUpstreams = nil

	ec, ew := EntryFrom(cp), EntryFrom(worker)
	if len(ec.ProxyUpstreams) != 0 || len(ew.ProxyUpstreams) != 0 {
		t.Fatal("前置条件：两者 upstream 都应为空")
	}
	if ec.HasLocalProxy {
		t.Error("控制面的 hasLocalProxy 应为 false（不需要代理）")
	}
	if !ew.HasLocalProxy {
		t.Error("计算节点的 hasLocalProxy 应为 true（该有代理，upstream 为空是故障）")
	}
}

// TestNodeEntryContractKeysAreFrozen 冻结 status 报告的字段集。
//
// 字段**只增不改**：协调器会按这些名字取值，改个名字就是破坏性变更。
// 这条测试失败时，要么你加字段（请同时更新 docs/ferry/contract.md），
// 要么你改了名字（请先确认契约版本策略）。
//
// 注意空值字段带 omitempty 不会出现，因此这里用**填满的**条目来测字段集，
// 并单独验证"失败项必须带 error"——那不是可选字段，是留痕要求。
func TestNodeEntryContractKeysAreFrozen(t *testing.T) {
	st := NodeStatus{
		NodeName: "n", NodeIP: "192.0.2.50", CollectedAt: time.Now(),
		Cluster: "c", ClusterKind: "member",
		Health: []string{"h"}, Notes: []string{"n"},
	}
	// 每个事实都给非零值：零值带 omitempty 不出现，那样测不到完整 schema。
	st.Facts.CAFingerprint = "fp"
	st.Facts.KubeletState = "active"
	st.Facts.KubeletConf = true
	st.Facts.BootstrapKubeletConf = true
	st.Facts.ClientCertCN = "cn"
	st.Facts.CertDaysLeft = 339
	st.Facts.ProxyUpstreams = []string{"192.0.2.31"}
	st.Facts.KubeletServer = "https://localhost:6443"
	st.Facts.KubeletVersion = "v1.36.4"
	st.Facts.ContainerdVersion = "2.3.5"
	st.Facts.Env.ProxyManifest = true
	st.Facts.GPU.Devices = 4

	got := jsonKeys(t, EntryFrom(st))
	want := []string{
		"node", "nodeIP", "collectedAt",
		"cluster", "clusterKind", "caFingerprint",
		"kubeletState", "kubeletConf", "bootstrapKubeletConf", "clientCertCN", "certDaysLeft",
		"hasLocalProxy", "proxyUpstreams", "kubeletServer",
		"kubeletVersion", "containerdVersion", "gpuDevices",
		"health", "notes",
	}
	assertSameKeys(t, got, want)

	// 零值事实必须省略：缺省即 false/0，不该体现成"采到了、值就是假"。
	zeroKeys := jsonKeys(t, EntryFrom(NodeStatus{NodeName: "n", NodeIP: "192.0.2.50"}))
	assertSameKeys(t, zeroKeys, []string{"node", "nodeIP"})

	// 采集失败项：必须带 node 与 error，且**不得**夹带零值事实——"没采到"不能被读成
	// "采到了、hasLocalProxy=false"。否则一台失联的计算节点会被读成"不需要代理"。
	errKeys := jsonKeys(t, NodeErrorEntry("cn-9", errors.New("连不上")))
	assertSameKeys(t, errKeys, []string{"node", "error"})
}

func jsonKeys(t *testing.T, v any) []string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func assertSameKeys(t *testing.T, got, want []string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("字段集不一致\n  实际: %v\n  期望: %v", got, want)
	}
}

// TestReportElapsedIsWallClockNotSum 钉住 elapsedMs 的**口径**：它是本次实际总耗时（真实流逝），
// 不是逐台耗时之和。串行时二者碰巧相等，并发之后差 N 倍，而消费方要的始终是"这次作业花了多久"。
func TestReportElapsedIsWallClockNotSum(t *testing.T) {
	rep := NewReport(ReportKindApply, "9.9.9", "cluster-b", false, time.Now().Add(-200*time.Millisecond))
	rep.AddItems([]BatchItem{
		{Node: "192.0.2.54", Result: &Result{Path: PathSource}, Elapsed: 200 * time.Millisecond},
		{Node: "192.0.2.55", Result: &Result{Path: PathSource}, Elapsed: 200 * time.Millisecond},
		{Node: "192.0.2.56", Result: &Result{Path: PathSource}, Elapsed: 200 * time.Millisecond},
		{Node: "192.0.2.57", Result: &Result{Path: PathSource}, Elapsed: 200 * time.Millisecond},
	})

	if rep.ElapsedMS < 150 || rep.ElapsedMS > 400 {
		t.Fatalf("elapsedMs = %d，期望约 200（真实流逝）而不是 800（逐台求和）", rep.ElapsedMS)
	}
	if rep.Summary.ElapsedMS != rep.ElapsedMS {
		t.Fatalf("summary.elapsedMs = %d 必须与顶层 %d 同源", rep.Summary.ElapsedMS, rep.ElapsedMS)
	}
	// 逐台耗时没有丢：它仍然在每一项里（表里的"耗时"列靠它）。
	if got := rep.Items[0].ElapsedMS; got != 200 {
		t.Fatalf("逐台耗时不能丢：items[0].elapsedMs = %d，期望 200", got)
	}
}
