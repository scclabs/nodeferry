package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckLinksValidatesAnchors(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.md")
	b := filepath.Join(dir, "b.md")
	if err := os.WriteFile(b, []byte("# 标题 B\n\n## 3.1 小节名称\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	content := "# 首页\n\n" +
		"[ok-local](#首页)\n" +
		"[ok-cross](b.md#31-小节名称)\n" +
		"[bad-local](#不存在)\n" +
		"[bad-cross](b.md#missing)\n"
	if err := os.WriteFile(a, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	anchors := map[string]map[string]bool{
		filepath.Clean(a): collectAnchors(a),
		filepath.Clean(b): collectAnchors(b),
	}
	got := checkLinks(a, "a.md", anchors)
	if len(got) != 2 {
		t.Fatalf("expected 2 broken anchor errors, got %d: %v", len(got), got)
	}
	if !strings.Contains(got[0], "#不存在") || !strings.Contains(got[1], "b.md#missing") {
		t.Fatalf("unexpected errors: %v", got)
	}
}

func TestCheckTablesCatchesOrphanTableBlock(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "t.md")
	content := "| col1 | col2 |\n| --- | --- |\n| a | b |\n\n正文打断了表格\n| c | d |\n"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got := checkTables(p, "t.md")
	if len(got) != 1 || !strings.Contains(got[0], "orphan table") {
		t.Fatalf("expected 1 orphan table error, got: %v", got)
	}
}
