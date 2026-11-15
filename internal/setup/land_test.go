package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/registry"
)

// writeLandFile 写一个测试文件（父目录自动建好）。
func writeLandFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUpsertClusterReplacesByName(t *testing.T) {
	list := []registry.Cluster{{Name: "cluster-a", CAFingerprint: strings.Repeat("a", 64)}}
	UpsertCluster(&list, registry.Cluster{Name: "cluster-b"})
	UpsertCluster(&list, registry.Cluster{Name: "cluster-a", CAFingerprint: strings.Repeat("b", 64)})
	if len(list) != 2 {
		t.Fatalf("同名集群应当被替换而不是追加，实际 %d 条: %+v", len(list), list)
	}
	if list[0].CAFingerprint != strings.Repeat("b", 64) {
		t.Errorf("同名集群应当被更新: %+v", list[0])
	}
}

func TestCopyKubeconfigRefusesDifferentContent(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.conf")
	dst := filepath.Join(dir, "dst.conf")
	writeLandFile(t, src, "first")

	if err := CopyKubeconfig(src, dst); err != nil {
		t.Fatalf("首次复制应当成功: %v", err)
	}
	// 内容相同 = 已完成：重跑 init 不该被自己上次的产物拦住。
	if err := CopyKubeconfig(src, dst); err != nil {
		t.Fatalf("内容相同应当视为已完成: %v", err)
	}
	// 内容不同 = 可能是运维手工换过的凭据，不能覆盖。
	writeLandFile(t, src, "second")
	err := CopyKubeconfig(src, dst)
	if err == nil {
		t.Fatal("内容不同时应当拒绝覆盖")
	}
	if got, _ := os.ReadFile(dst); string(got) != "first" {
		t.Errorf("目标文件被改动了: %q", got)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("kubeconfig 含凭据，权限应当是 0600，实际 %o", fi.Mode().Perm())
	}
}

func TestCopyKubeconfigNeedsSource(t *testing.T) {
	err := CopyKubeconfig("", filepath.Join(t.TempDir(), "dst.conf"))
	if err == nil {
		t.Fatal("没有来源文件时必须报错，而不是写一个空凭据")
	}
}
