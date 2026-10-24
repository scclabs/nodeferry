package move

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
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

// TestNodeLockPreventsConcurrentRuns 锁定"同一节点不允许被两次搬运同时操作"。
//
// 用 flock 而不是写 pid 文件：进程无论怎么死，锁都由内核释放，因此中断不会留下挡住重跑的
// 陈旧锁——这正是"重跑就是续跑"能成立的前提。
func TestNodeLockPreventsConcurrentRuns(t *testing.T) {
	dir := t.TempDir()
	release, err := AcquireLock(dir, "192.168.3.54")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(dir, "192.168.3.54"); err == nil {
		t.Fatal("同一节点并发搬运必须被拒绝")
	} else if !strings.Contains(err.Error(), "pid=") {
		t.Fatalf("错误信息应指出持锁进程，实际: %v", err)
	}
	release()
	again, err := AcquireLock(dir, "192.168.3.54")
	if err != nil {
		t.Fatalf("释放后应能再次加锁: %v", err)
	}
	again()
}

// TestNodeLockIsPerNode 锁定锁的粒度：不同节点互不影响。
func TestNodeLockIsPerNode(t *testing.T) {
	dir := t.TempDir()
	r1, err := AcquireLock(dir, "192.168.3.54")
	if err != nil {
		t.Fatal(err)
	}
	defer r1()
	r2, err := AcquireLock(dir, "192.168.3.55")
	if err != nil {
		t.Fatalf("不同节点不应互相阻塞: %v", err)
	}
	r2()
}

func TestStepOrderIsFixedAndComplete(t *testing.T) {
	want := []string{"preflight", "target-prep", "source-cleanup", "detach", "render-proxy", "join", "verify"}
	got := StepOrderFor(PathSource)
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

// TestNoSourceStepsShape 锁定无源路径的步骤表：没有源集群相关的两步，
// 且 node-reset 必须排在 render-proxy/join 之前（清理先于改代理与 join）。
func TestNoSourceStepsShape(t *testing.T) {
	got := StepOrderFor(PathNoSource)
	want := []string{"preflight", "target-prep", "node-reset", "render-proxy", "join", "verify"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("无源步骤顺序 = %v，期望 %v", got, want)
	}
	for _, forbidden := range []string{"source-cleanup", "detach"} {
		if contains(got, forbidden) {
			t.Fatalf("无源路径不应包含 %s（没有源集群）", forbidden)
		}
	}
	// 破坏性步骤必须在非破坏性步骤之后
	seenDestructive := false
	for _, st := range NoSourceSteps() {
		if st.Destructive {
			seenDestructive = true
			continue
		}
		if seenDestructive && st.ID != "verify" {
			t.Fatalf("非破坏性步骤 %s 出现在破坏性步骤之后", st.ID)
		}
	}
	if StepOrderFor(PathSource)[0] != "preflight" || len(StepOrderFor(PathSource)) != len(DefaultSteps()) {
		t.Fatal("有源路径应当用 move 步骤表")
	}
}

// TestResolveRequiresTo 覆盖参数校验（不需要真实集群：目标为空时在读注册表之前就应当报错）。
func TestResolveRequiresTo(t *testing.T) {
	s := &Session{Opts: Options{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	err := s.resolve(context.Background())
	if err == nil || !strings.Contains(err.Error(), "--to") {
		t.Fatalf("缺少 --to 必须报错，实际: %v", err)
	}
}

// TestResolveNodeWithoutFromClient 是一条回归用例：
// 还没判定出源集群时（fromClient == nil），resolveNode 曾经无条件调用
// s.fromClient.Nodes() 而直接 nil panic——真实后果是接入路径一执行就崩。
// 这里按名字解析会在触达 SSH 之前返回可操作的错误，因此不需要任何真实主机。
func TestResolveNodeWithoutFromClient(t *testing.T) {
	s := &Session{
		Opts: Options{Node: "cn-192-168-3-54"},
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	err := s.resolveNode(context.Background())
	if err == nil {
		t.Fatal("源集群未知时按名字解析应当报错（目标集群里还没有这个节点）")
	}
	if !strings.Contains(err.Error(), "改用 IP") {
		t.Fatalf("错误信息应当给出可操作的下一步，实际: %v", err)
	}
}

// TestResolveNodeRequiresNode 覆盖"取不到值 = 失败"。
func TestResolveNodeRequiresNode(t *testing.T) {
	s := &Session{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := s.resolveNode(context.Background()); err == nil {
		t.Fatal("未指定 --node 必须报错")
	}
}

// TestNoSourceStepsNeverTouchSourceCluster 结构性约束：无源步骤表里的每一步都不应依赖源集群。
// 通过检查步骤函数指针是否为 nil 之外，还断言步骤表里不含 move 专属的两步
// （它们内部会访问 fromClient）。
func TestNoSourceStepsNeverTouchSourceCluster(t *testing.T) {
	moveOnly := map[string]bool{"source-cleanup": true, "detach": true}
	for _, st := range NoSourceSteps() {
		if moveOnly[st.ID] {
			t.Fatalf("无源步骤表不应包含 %s", st.ID)
		}
		if st.Do == nil {
			t.Fatalf("步骤 %s 缺少动作函数", st.ID)
		}
	}
}

// TestVerifyOnlyStepsShape 锁定"已是目标成员"的路径：只有一个只读步骤。
//
// 这一条是幂等的关键：把"已经搬完了"从错误变成验收，重跑才永远有意义。
func TestVerifyOnlyStepsShape(t *testing.T) {
	got := StepOrderFor(PathVerifyOnly)
	if len(got) != 1 || got[0] != "verify" {
		t.Fatalf("只做验收的路径应只有 verify，得到 %v", got)
	}
	for _, st := range VerifyOnlySteps() {
		if st.Destructive {
			t.Fatalf("只做验收的路径不允许有破坏性步骤: %s", st.ID)
		}
	}
}

// TestEveryPathEndsWithVerify 锁定"任何一条路都以便于人判断的验收收尾"。
func TestEveryPathEndsWithVerify(t *testing.T) {
	for _, p := range []Path{PathSource, PathNoSource, PathVerifyOnly} {
		steps := stepsFor(p)
		if len(steps) == 0 || steps[len(steps)-1].ID != "verify" {
			t.Fatalf("路径 %s 的最后一步应当是 verify", p)
		}
	}
}

// TestFirstStepIsNeverDestructive 锁定"顺序即安全"的第一条：每条路径的第一步都不是破坏性动作。
func TestFirstStepIsNeverDestructive(t *testing.T) {
	for _, p := range []Path{PathSource, PathNoSource, PathVerifyOnly} {
		if stepsFor(p)[0].Destructive {
			t.Fatalf("路径 %s 的第一步不允许是破坏性动作", p)
		}
	}
}
