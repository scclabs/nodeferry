package actions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
)

// TestJoinEnsureKubeletCACert 穷举"要不要把 hub 下发的 CA 落到 kubelet 读的路径上"。
//
// 真机来由（2026-11-14，`.54`）：kubespray 的约定是 /etc/kubernetes/pki 软链到
// /etc/kubernetes/ssl，于是 kubeadm 写 pki/ca.crt 就等于写 kubelet 读的 ssl/ca.crt。
// 一旦那个软链是**真目录**（不在本工具职责内，但现场会有人留下这种形状），两个路径就是两个
// 文件：cutover 删掉 ssl/ca.crt 之后 kubeadm 把 CA 落到 pki/ca.crt，kubelet 读 ssl/ca.crt
// 读不到，进程直接退出，而 kubeadm 只在 4 分钟后报一句 `kubelet-wait-bootstrap` 超时。
//
// 判据是"两个目录是不是同一个实体"，所以这里用真的符号链接与真目录来钉，不靠字符串。
func TestJoinEnsureKubeletCACert(t *testing.T) {
	// 正常布局：pki 是 ssl 的软链 → 不写（kubeadm 自己下载并做 token 哈希校验，别抢它的活）。
	t.Run("symlink layout: do not write", func(t *testing.T) {
		n := newFakeNode(t)
		caPEM, fp := joinNewCA(t)
		n.mkdirAll(joinCACertDir)
		n.symlink(joinCACertDir, joinPKIDir)

		note, err := joinEnsureKubeletCACert(specDeps(n), caSpec(caPEM, fp))
		if err != nil {
			t.Fatalf("symlink layout should not error: %v", err)
		}
		if note != "" {
			t.Fatalf("symlink layout should do nothing, got note=%q", note)
		}
		if _, ok := n.node().ReadFile(joinCACertPath); ok {
			t.Fatalf("symlink layout must not write %s: that file is downloaded by kubeadm and checked against the token hash", joinCACertPath)
		}
	})

	// 偏离布局：pki 与 ssl 都是真目录（.54 的真机形状）→ 落盘，并留下说明。
	t.Run("off-layout: place the CA at the path kubelet reads", func(t *testing.T) {
		n := newFakeNode(t)
		caPEM, fp := joinNewCA(t)
		n.mkdirAll(joinCACertDir)
		n.mkdirAll(joinPKIDir) // real directory, not a symlink

		note, err := joinEnsureKubeletCACert(specDeps(n), caSpec(caPEM, fp))
		if err != nil {
			t.Fatalf("off-layout should write to disk: %v", err)
		}
		if !strings.Contains(note, joinCACertPath) || !strings.Contains(note, joinPKIDir) {
			t.Fatalf("the note must say where it was placed and why (both paths must appear): %q", note)
		}
		got, ok := n.node().ReadFile(joinCACertPath)
		if !ok {
			t.Fatalf("off-layout must write %s", joinCACertPath)
		}
		if string(got) != string(caPEM) {
			t.Fatalf("the placed CA is not the same one issued by hub")
		}
	})

	// 已在位：不覆盖现场那一份（可能是 kubeadm 刚下载的、也可能是别人手工修的）。
	t.Run("CA already in place: do not overwrite", func(t *testing.T) {
		n := newFakeNode(t)
		caPEM, fp := joinNewCA(t)
		n.mkdirAll(joinPKIDir)
		n.write(joinCACertPath, "the one already on the node")

		note, err := joinEnsureKubeletCACert(specDeps(n), caSpec(caPEM, fp))
		if err != nil || note != "" {
			t.Fatalf("should not act when already in place: note=%q err=%v", note, err)
		}
		got, _ := n.node().ReadFile(joinCACertPath)
		if string(got) != "the one already on the node" {
			t.Fatalf("file already in place was overwritten: %q", got)
		}
	})

	// hub 没给这份材料（旧 hub）：不动手、不报错——正常布局本来也不需要它。
	t.Run("hub did not send a CA: do nothing", func(t *testing.T) {
		n := newFakeNode(t)
		_, fp := joinNewCA(t)
		n.mkdirAll(joinCACertDir)
		n.mkdirAll(joinPKIDir)

		note, err := joinEnsureKubeletCACert(specDeps(n), caSpec(nil, fp))
		if err != nil || note != "" {
			t.Fatalf("with no material it should quietly do nothing: note=%q err=%v", note, err)
		}
		if _, ok := n.node().ReadFile(joinCACertPath); ok {
			t.Fatalf("must not conjure a CA when there is no material")
		}
	})

	// 材料与本次 join 的 CA 指纹不一致：**拒绝写**（写下去等于让节点信任一个说不清的 CA）。
	t.Run("CA fingerprint differs from this join: error and do not write", func(t *testing.T) {
		n := newFakeNode(t)
		caPEM, _ := joinNewCA(t)
		_, otherFP := joinNewCA(t)
		n.mkdirAll(joinCACertDir)
		n.mkdirAll(joinPKIDir)

		note, err := joinEnsureKubeletCACert(specDeps(n), caSpec(caPEM, otherFP))
		if err == nil {
			t.Fatalf("a fingerprint mismatch must error (note=%q)", note)
		}
		if _, ok := n.node().ReadFile(joinCACertPath); ok {
			t.Fatalf("must never write to disk on a fingerprint mismatch")
		}
	})

	// 判据读不到（ssl 目录不在）：不动手、不报错——判据读不出来时不猜，与别处口径一致。
	t.Run("ssl directory absent: do nothing", func(t *testing.T) {
		n := newFakeNode(t)
		caPEM, fp := joinNewCA(t)
		n.mkdirAll(joinPKIDir)

		note, err := joinEnsureKubeletCACert(specDeps(n), caSpec(caPEM, fp))
		if err != nil || note != "" {
			t.Fatalf("when the check cannot be read it should quietly do nothing: note=%q err=%v", note, err)
		}
	})
}

// caSpec 拼一份带 CA 材料的 JoinSpec（其余字段与 specFixture 一致）。
func caSpec(caPEM []byte, fingerprint string) contract.JoinSpec {
	spec := specFixture()
	spec.CACertHash = "sha256:" + fingerprint
	spec.CACertPEM = string(caPEM)
	return spec
}

// mkdirAll 造目录（真实落到 fakeNode 的根下）。
func (n *fakeNode) mkdirAll(path string) {
	n.t.Helper()
	if err := n.node().MkdirAll(path, 0o755); err != nil {
		n.t.Fatalf("create directory %s failed: %v", path, err)
	}
}

// symlink 造符号链接：软链布局（kubespray 的正常形状）只能这样钉出来。
func (n *fakeNode) symlink(target, link string) {
	n.t.Helper()
	realLink := filepath.Join(n.root, strings.TrimPrefix(link, "/"))
	if err := os.MkdirAll(filepath.Dir(realLink), 0o755); err != nil {
		n.t.Fatalf("create symlink parent directory failed: %v", err)
	}
	realTarget := filepath.Join(n.root, strings.TrimPrefix(target, "/"))
	if err := os.Symlink(realTarget, realLink); err != nil {
		n.t.Fatalf("create symlink %s → %s failed: %v", link, target, err)
	}
}
