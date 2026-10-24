package move

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/config"
)

// TestParseDigest 锁定"取不到值 = 失败"：远端 sha256 输出不可信时必须报错。
//
// 旧实现把 ExitError 当成"文件不存在"并返回空串，于是两侧都读不到时会得到
// "" == "" 判"一致"——runtime 文件根本没核对却报绿灯（bash 版就有这个问题）。
func TestParseDigest(t *testing.T) {
	valid := strings.Repeat("ab12", 16) // 64 位小写十六进制

	d, err := parseDigest("cn-50", "/etc/containerd/config.toml", valid+"\n")
	if err != nil {
		t.Fatalf("合法输入不应报错: %v", err)
	}
	if !d.Exists || d.SHA256 != valid {
		t.Fatalf("解析结果不对: %+v", d)
	}

	d, err = parseDigest("cn-50", "/usr/local/bin/runc", "MISSING\n")
	if err != nil || d.Exists {
		t.Fatalf("MISSING 应解析为不存在: %+v err=%v", d, err)
	}
	if got := d.String(); got != "缺失" {
		t.Fatalf("缺失文件的描述应为缺失，得到 %q", got)
	}

	for _, bad := range []string{"", "abc", valid + "zz", valid + "\n" + valid} {
		if _, err := parseDigest("cn-50", "/x", bad); err == nil {
			t.Fatalf("输出 %q 必须报错，绝不能退化成空==空判一致", bad)
		}
	}
}

// TestBackupRootEnv 锁定 move.snapshotDir 真的传给了节点脚本。
// 此前这个配置项无人消费，快照永远落在 ${TOOLS_DIR}/backup，运维以为配了而备份库其实没变。
func TestBackupRootEnv(t *testing.T) {
	s := &Session{}
	if got := s.backupRootEnv(); got != "" {
		t.Fatalf("未配置 snapshotDir 时不应传 BACKUP_ROOT，得到 %q", got)
	}
	s.Cfg.Move.SnapshotDir = "/data/nf/backup"
	if got, want := s.backupRootEnv(), " BACKUP_ROOT=/data/nf/backup"; got != want {
		t.Fatalf("得到 %q，期望 %q", got, want)
	}
	// 带空格的路径必须被安全引用（脚本侧按单词切分环境变量）
	s.Cfg.Move.SnapshotDir = "/data/nf backup"
	if got, want := s.backupRootEnv(), " BACKUP_ROOT='/data/nf backup'"; got != want {
		t.Fatalf("得到 %q，期望 %q", got, want)
	}
}

// TestFirstUnfinishedStartsAtFirstHole 锁定"从第一个未成功步骤继续"（含中间空洞）。
// Run 的续跑起点完全由这个返回值决定，不能另写一套跳过规则。
func TestFirstUnfinishedStartsAtFirstHole(t *testing.T) {
	dir := t.TempDir()
	job, err := NewJob(dir, KindMove, "mlops", "maas", "192.168.3.54")
	if err != nil {
		t.Fatal(err)
	}
	order := StepOrder()
	if len(order) < 3 {
		t.Fatalf("步骤表太短: %v", order)
	}
	for _, r := range []StepRecord{
		{ID: order[0], Status: StatusOK},
		{ID: order[1], Status: StatusFailed},
		{ID: order[2], Status: StatusOK}, // 空洞之后的已完成步骤
	} {
		if err := job.Record(r); err != nil {
			t.Fatal(err)
		}
	}
	again, err := OpenJob(dir, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	from, ok := again.FirstUnfinished(order)
	if !ok {
		t.Fatal("有未完成步骤却报告已全部完成")
	}
	if from != order[1] {
		t.Fatalf("应从第一个未成功步骤 %s 继续，得到 %q", order[1], from)
	}
	if idx := indexOf(order, from); idx != 1 {
		t.Fatalf("indexOf(%v, %q) = %d，期望 1", order, from, idx)
	}
}

// TestReconcileOptionsKeepsJournalDangerousFlags 锁定"续跑不因忘加参数而改变行为"。
//
// 真实场景：原作业带 --clean-target，失败在 source-cleanup；续跑时忘了加，
// 旧实现就会不清目标侧残留直接 join，节点带着旧 podCIDR 进入目标集群。
func TestReconcileOptionsKeepsJournalDangerousFlags(t *testing.T) {
	dir := t.TempDir()
	job, err := NewJob(dir, KindMove, "mlops", "maas", "192.168.3.54")
	if err != nil {
		t.Fatal(err)
	}
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 1) 首次执行：命令行给了 --clean-target，必须落台账
	first := &Session{Cfg: config.Config{}, Log: discard, Job: job, Opts: Options{Kind: KindMove, CleanTarget: true}}
	first.reconcileOptions()
	if !job.CleanTarget {
		t.Fatal("首次执行应把 cleanTarget 写进台账")
	}

	// 2) 续跑：命令行什么都没给，必须以台账为准
	reopened, err := OpenJob(dir, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	resumed := &Session{Cfg: config.Config{}, Log: discard, Job: reopened, Opts: Options{Kind: KindMove, Resume: true}}
	resumed.reconcileOptions()
	if !resumed.Opts.CleanTarget {
		t.Fatal("续跑时必须沿用台账里的 cleanTarget（否则会带着旧 podCIDR join）")
	}

	// 3) 显式重新指定（值为 false）则覆盖台账
	override := &Session{Cfg: config.Config{}, Log: discard, Job: reopened,
		Opts: Options{Kind: KindMove, Resume: true, CleanTargetSet: true}}
	override.reconcileOptions()
	if override.Opts.CleanTarget {
		t.Fatal("显式未指定 clean-target 时应覆盖为 false")
	}
	if reopened.CleanTarget {
		t.Fatal("覆盖后应同步回台账")
	}
}

func TestRenderNginxConfListsAllControlPlanes(t *testing.T) {
	conf := renderNginxConf([]string{"192.168.3.23", "192.168.3.21", "192.168.3.22"}, 6443)
	for _, ip := range []string{"192.168.3.21", "192.168.3.22", "192.168.3.23"} {
		if !strings.Contains(conf, "server "+ip+":6443;") {
			t.Fatalf("缺少控制面 %s:\n%s", ip, conf)
		}
	}
	if !strings.Contains(conf, "listen        127.0.0.1:6443;") {
		t.Fatal("必须监听 127.0.0.1:6443（不能暴露到 0.0.0.0）")
	}
	// upstream 必须排序稳定，否则每次渲染 checksum 都变、白白重建静态 Pod
	if strings.Index(conf, "192.168.3.21") > strings.Index(conf, "192.168.3.22") {
		t.Fatal("upstream 未按稳定顺序输出")
	}
}

func TestRenderNginxConfNoForeignCluster(t *testing.T) {
	conf := renderNginxConf([]string{"192.168.3.21"}, 6443)
	if strings.Contains(conf, "192.168.3.31") {
		t.Fatal("渲染结果里不得出现目标集群以外的控制面")
	}
}

func TestRenderNginxPod(t *testing.T) {
	pod := renderNginxPod("registry.local/nginx:1.30.1-alpine", "abc123")
	if !strings.Contains(pod, "image: registry.local/nginx:1.30.1-alpine") {
		t.Fatalf("镜像未替换:\n%s", pod)
	}
	if !strings.Contains(pod, `nginx-cfg-checksum: "abc123"`) {
		t.Fatalf("checksum 未替换:\n%s", pod)
	}
	if !strings.Contains(pod, "hostNetwork: true") {
		t.Fatal("必须是 hostNetwork 静态 Pod")
	}
}

func TestParseSnapshotDir(t *testing.T) {
	out := `[INFO] 停 kubelet
[INFO] 快照目录: /root/tools/backup/rollback-pre-move-20261024-003945
[INFO] 含: cluster-files.tar.gz meta.env restore.sh
[INFO] 回滚: /root/tools/backup/rollback-pre-move-20261024-003945/restore.sh
`
	got := parseSnapshotDir(out)
	if got != "/root/tools/backup/rollback-pre-move-20261024-003945" {
		t.Fatalf("解析到 %q（不得包含 /restore.sh）", got)
	}
	if parseSnapshotDir("nothing here") != "" {
		t.Fatal("无匹配时应返回空串")
	}
	if parseSnapshotDir("[INFO] 快照目录: /root/tools/backup/rollback-maas-20261024-003945") !=
		"/root/tools/backup/rollback-maas-20261024-003945" {
		t.Fatal("带集群标签的快照目录应能解析")
	}
}

func TestJournalLifecycle(t *testing.T) {
	dir := t.TempDir()
	job, err := NewJob(dir, KindMove, "mlops", "maas", "192.168.3.54")
	if err != nil {
		t.Fatal(err)
	}
	if err := job.Record(StepRecord{ID: "preflight", Title: "预检", Status: StatusOK, ElapsedMS: 1700}); err != nil {
		t.Fatal(err)
	}
	if err := job.Record(StepRecord{ID: "snapshot", Title: "快照", Status: StatusFailed, Err: "boom"}); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenJob(dir, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := reopened.Status("preflight"); !ok || st != StatusOK {
		t.Fatalf("preflight 状态 = %q ok=%v", st, ok)
	}
	first, ok := reopened.FirstUnfinished(StepOrder())
	if !ok || first != "snapshot" {
		t.Fatalf("resume 应从第一个未成功步骤开始，得到 %q", first)
	}
	if !strings.Contains(reopened.Summary(), "✓preflight") {
		t.Fatalf("摘要应包含已完成步骤: %s", reopened.Summary())
	}

	// latest 软链应指向本作业
	latest, err := OpenJob(dir, "")
	if err != nil {
		t.Fatalf("latest 打开失败: %v", err)
	}
	if latest.ID != job.ID {
		t.Fatalf("latest 指向 %s，期望 %s", latest.ID, job.ID)
	}

	if _, err := List(dir); err != nil {
		t.Fatalf("List 失败: %v", err)
	}
}

func TestJournalResumeAfterAllOK(t *testing.T) {
	dir := t.TempDir()
	job, _ := NewJob(dir, KindMove, "a", "b", "10.0.0.1")
	for _, id := range StepOrder() {
		_ = job.Record(StepRecord{ID: id, Status: StatusOK})
	}
	again, _ := OpenJob(dir, job.ID)
	if _, ok := again.FirstUnfinished(StepOrder()); ok {
		t.Fatal("全部成功时不应还有未完成步骤")
	}
}

func TestNodeLockPreventsConcurrentJobs(t *testing.T) {
	dir := t.TempDir()
	release, err := AcquireLock(dir, "192.168.3.54", "job-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(dir, "192.168.3.54", "job-2"); err == nil {
		t.Fatal("同一节点并发平移必须被拒绝")
	} else if !strings.Contains(err.Error(), "job-1") {
		t.Fatalf("错误信息应指出占用者，实际: %v", err)
	}
	release()
	if _, err := AcquireLock(dir, "192.168.3.54", "job-3"); err != nil {
		t.Fatalf("释放后应能再次加锁: %v", err)
	}
}

func TestJobIDIsFilesystemSafe(t *testing.T) {
	dir := t.TempDir()
	job, err := NewJob(dir, KindMove, "mlops", "maas", "cn-192-168-3-54")
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(job.ID, "/: ") {
		t.Fatalf("作业 ID 含不安全字符: %s", job.ID)
	}
}

func TestStepOrderIsFixedAndComplete(t *testing.T) {
	want := []string{"preflight", "snapshot", "target-prep", "source-cleanup", "detach", "render-proxy", "join", "verify"}
	got := StepOrder()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("步骤顺序变化会影响安全性，得到 %v", got)
	}
	// 破坏性步骤必须在非破坏性步骤之后
	steps := DefaultSteps()
	seenDestructive := false
	for _, s := range steps {
		if s.Destructive {
			seenDestructive = true
			continue
		}
		if seenDestructive && s.ID != "verify" {
			t.Fatalf("非破坏性步骤 %s 出现在破坏性步骤之后", s.ID)
		}
	}
}

func TestIsIP(t *testing.T) {
	if !isIP("192.168.3.54") || isIP("cn-192-168-3-54") || isIP("") {
		t.Fatal("isIP 判断有误")
	}
}

// TestJoinStepsShape 锁定接入模式的步骤表：没有源集群相关的三步，
// 且 node-reset 必须排在 render-proxy/join 之前（清理先于改代理与 join）。
func TestJoinStepsShape(t *testing.T) {
	got := StepOrderFor(KindJoin)
	want := []string{"preflight", "target-prep", "node-reset", "render-proxy", "join", "verify"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("接入步骤顺序 = %v，期望 %v", got, want)
	}
	for _, forbidden := range []string{"snapshot", "source-cleanup", "detach"} {
		if contains(got, forbidden) {
			t.Fatalf("接入模式不应包含 %s（没有源集群）", forbidden)
		}
	}
	// 破坏性步骤必须在非破坏性步骤之后
	seenDestructive := false
	for _, st := range JoinSteps() {
		if st.Destructive {
			seenDestructive = true
			continue
		}
		if seenDestructive && st.ID != "verify" {
			t.Fatalf("非破坏性步骤 %s 出现在破坏性步骤之后", st.ID)
		}
	}
	if StepOrderFor("")[0] != "preflight" || len(StepOrderFor("")) != len(DefaultSteps()) {
		t.Fatal("未知类型应当回退到 move 步骤表")
	}
}

func TestNewJobJoinIDAndSummary(t *testing.T) {
	dir := t.TempDir()
	job, err := NewJob(dir, KindJoin, "", "mlops", "192.168.3.54")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(job.ID, "-join-mlops") {
		t.Fatalf("接入作业 ID 应体现类型与目标集群: %s", job.ID)
	}
	if job.Kind != KindJoin {
		t.Fatalf("Kind = %q", job.Kind)
	}
	if !strings.Contains(job.Summary(), "接入mlops") {
		t.Fatalf("摘要应说明是接入: %s", job.Summary())
	}
	// 台账落盘后 kind 必须保留，否则 resume 会走错步骤表
	again, err := OpenJob(dir, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Kind != KindJoin {
		t.Fatalf("重新打开后 Kind = %q，必须是 join", again.Kind)
	}
	if first, ok := again.FirstUnfinished(StepOrderFor(again.Kind)); !ok || first != "preflight" {
		t.Fatalf("续跑起点 = %q ok=%v", first, ok)
	}
}

// TestResolveJoinRequiresTo 覆盖接入模式的参数校验（不需要真实集群：
// 目标为空时在读注册表之前就应当报错）。
func TestResolveJoinRequiresTo(t *testing.T) {
	s := &Session{joinOnly: true, Opts: Options{Kind: KindJoin}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	err := s.resolve(context.Background())
	if err == nil || !strings.Contains(err.Error(), "--to") {
		t.Fatalf("接入模式缺少 --to 必须报错，实际: %v", err)
	}
}

// TestResolveNodeJoinModeHasNoFromClient 是一条回归用例：
// 接入模式没有源集群（fromClient == nil），resolveNode 曾经无条件调用
// s.fromClient.Nodes() 而直接 nil panic——真实后果是 `join` 一执行就崩。
// 这里按名字解析会在触达 SSH 之前返回可操作的错误，因此不需要任何真实主机。
func TestResolveNodeJoinModeHasNoFromClient(t *testing.T) {
	s := &Session{
		joinOnly: true,
		Opts:     Options{Kind: KindJoin, Node: "cn-192-168-3-54"},
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	err := s.resolveNode(context.Background())
	if err == nil {
		t.Fatal("接入模式按名字解析应当报错（目标集群里还没有这个节点）")
	}
	if !strings.Contains(err.Error(), "改用 IP") {
		t.Fatalf("错误信息应当给出可操作的下一步，实际: %v", err)
	}
}

// TestResolveNodeRequiresNode 覆盖"取不到值 = 失败"。
func TestResolveNodeRequiresNode(t *testing.T) {
	s := &Session{joinOnly: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := s.resolveNode(context.Background()); err == nil {
		t.Fatal("未指定 --node 必须报错")
	}
}

// TestJoinStepsNeverTouchSourceCluster 结构性约束：接入步骤表里的每一步都不应依赖源集群。
// 通过检查步骤函数指针是否为 nil 之外，还断言步骤表里不含 move 专属的三步
// （它们内部会访问 fromClient）。
func TestJoinStepsNeverTouchSourceCluster(t *testing.T) {
	moveOnly := map[string]bool{"snapshot": true, "source-cleanup": true, "detach": true}
	for _, st := range JoinSteps() {
		if moveOnly[st.ID] {
			t.Fatalf("接入步骤表不应包含 %s", st.ID)
		}
		if st.Do == nil {
			t.Fatalf("步骤 %s 缺少动作函数", st.ID)
		}
	}
}
