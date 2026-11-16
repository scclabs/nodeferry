package actions

import (
	"os"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
)

func specFixture() contract.JoinSpec {
	return contract.JoinSpec{
		URL:            "192.0.2.11:6443",
		Token:          "abcdef.0123456789abcdef",
		CACertHash:     "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		ServerOverride: "localhost:6443",
	}
}

func specDeps(n *fakeNode) Deps {
	return Deps{Node: n.node(), Host: "exec-01", ToolsDir: "/var/lib/nodeferry", LogsDir: "/var/lib/nodeferry/logs"}
}

// TestJoinSpecRoundTrip 是最基本的一条：cutover 写下去的东西，join 必须原样读回来。
// 两边共用 contract.JoinSpec 与同一份编码，就是为了不让"格式"成为两侧各自的实现细节。
func TestJoinSpecRoundTrip(t *testing.T) {
	n := newFakeNode(t)
	deps := specDeps(n)
	want := specFixture()

	if err := writeJoinSpec(deps, want); err != nil {
		t.Fatalf("write credential failed: %v", err)
	}
	got, ok, err := readJoinSpec(deps)
	if err != nil || !ok {
		t.Fatalf("read credential failed: ok=%v err=%v", ok, err)
	}
	if got != want {
		t.Fatalf("read-back credential mismatch:\n got=%+v\nwant=%+v", got, want)
	}
}

// TestJoinSpecFileIsMode0600 是契约 §3 的硬要求：明文 token 不能给同机其他用户读。
func TestJoinSpecFileIsMode0600(t *testing.T) {
	n := newFakeNode(t)
	deps := specDeps(n)
	if err := writeJoinSpec(deps, specFixture()); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(deps.Node.Path(joinSpecPath(deps)))
	if err != nil {
		t.Fatalf("credential file should exist: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credential file permissions should be 600, got %o", perm)
	}
	// 全文件内容必须就是那份 JSON，不能混进 shell 片段（Go 原生实现里没人去 `.` 它）。
	data, _ := deps.Node.ReadFile(joinSpecPath(deps))
	if strings.Contains(string(data), "export ") {
		t.Fatalf("credential file must not be a shell script: %s", data)
	}
}

// TestJoinSpecMissingIsNotAnError 锁住"没收到 cutover 的节点就是没有凭据"：
// 这不是错误，join 该按自己的判据决定怎么办（契约 §2.4 的 LiJ 条：旧身份不存在不是错误）。
func TestJoinSpecMissingIsNotAnError(t *testing.T) {
	n := newFakeNode(t)
	_, ok, err := readJoinSpec(specDeps(n))
	if err != nil {
		t.Fatalf("a missing credential should not be an error: %v", err)
	}
	if ok {
		t.Fatal("ok should be false when the credential does not exist")
	}
}

// TestJoinSpecRejectsIncomplete 锁住"半填凭据拦在窗口之前"。
func TestJoinSpecRejectsIncomplete(t *testing.T) {
	n := newFakeNode(t)
	deps := specDeps(n)

	cases := map[string]contract.JoinSpec{
		"missing url":      {Token: "abcdef.0123456789abcdef", CACertHash: "sha256:x"},
		"missing token":    {URL: "192.0.2.11:6443", CACertHash: "sha256:x"},
		"missing caHash":   {URL: "192.0.2.11:6443", Token: "abcdef.0123456789abcdef"},
		"empty credential": {},
	}
	for name, spec := range cases {
		if err := writeJoinSpec(deps, spec); err == nil {
			t.Fatalf("%s: an incomplete credential must be rejected", name)
		}
		if deps.Node.FileExists(joinSpecPath(deps)) {
			t.Fatalf("%s: a rejected credential must not be written to disk", name)
		}
	}
}

// TestJoinSpecTruncatedFileIsReported 是崩溃现场：文件写了一半。
// 这时必须报"需要重新下发"，而不是带着半个 token 去 kubeadm。
func TestJoinSpecTruncatedFileIsReported(t *testing.T) {
	n := newFakeNode(t)
	deps := specDeps(n)
	if err := writeJoinSpec(deps, specFixture()); err != nil {
		t.Fatal(err)
	}
	// 直接截断文件（模拟掉电时只写了一半）。
	if err := os.Truncate(deps.Node.Path(joinSpecPath(deps)), 12); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readJoinSpec(deps); err == nil {
		t.Fatal("a truncated credential must error")
	} else if !strings.Contains(err.Error(), "re-issued") {
		t.Fatalf("the error must state the consequence (needs to be re-issued), got: %v", err)
	}
}

// TestJoinSpecSemanticallyEmptyIsReported 文件是合法 JSON 但字段被清空（例如被手工改过）：
// 同样必须拦下，因为 join 会拿它去连集群。
func TestJoinSpecSemanticallyEmptyIsReported(t *testing.T) {
	n := newFakeNode(t)
	deps := specDeps(n)
	if err := deps.Node.WriteFile(joinSpecPath(deps), []byte(`{"url":"192.0.2.11:6443","token":"   "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readJoinSpec(deps); err == nil {
		t.Fatal("a blank token must be treated as incomplete")
	}
}

// TestJoinSpecRemoveIsIdempotent 锁住"删两次也算成功"：join 成功与收尾清理都会删它。
func TestJoinSpecRemoveIsIdempotent(t *testing.T) {
	n := newFakeNode(t)
	deps := specDeps(n)
	if err := writeJoinSpec(deps, specFixture()); err != nil {
		t.Fatal(err)
	}
	if err := removeJoinSpec(deps); err != nil {
		t.Fatalf("first delete failed: %v", err)
	}
	if deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("credential file should have been deleted")
	}
	if err := removeJoinSpec(deps); err != nil {
		t.Fatalf("repeated deletion should be idempotent: %v", err)
	}
}

// TestJoinSpecLivesOutsidePurgedDirs 记录一个载体选择：凭据必须活在 cutover/reset 不会清理的地方。
// ToolsDir 是节点工作目录；写死断言是为了防止将来"顺手"把它挪进 /etc/kubernetes 或 /var/lib/kubelet
// ——那会让 cutover 删身份时把自己的凭据一起删掉，窗口就断在那里。
func TestJoinSpecLivesOutsidePurgedDirs(t *testing.T) {
	deps := Deps{Node: newFakeNode(t).node(), Host: "exec-01", ToolsDir: "/var/lib/nodeferry"}
	path := joinSpecPath(deps)
	for _, purged := range []string{"/etc/kubernetes/", "/var/lib/kubelet/", "/etc/cni/", "/var/lib/cni/"} {
		if strings.HasPrefix(path, purged) {
			t.Fatalf("join credential must not be placed in a directory that gets cleaned: %s", path)
		}
	}
	if path != "/var/lib/nodeferry/join-spec.json" {
		t.Fatalf("credential path changed (both sides must be updated together): %s", path)
	}
}
