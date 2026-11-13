package rolecfg_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/rolecfg"
)

func TestMoveDefaults(t *testing.T) {
	dir := home(t)
	m, err := rolecfg.DefaultMove()
	if err != nil {
		t.Fatalf("DefaultMove: %v", err)
	}
	if want := filepath.Join(dir, ".nodeferry", "hub.sock"); m.Socket != want {
		t.Errorf("默认 socket = %q，期望 %q", m.Socket, want)
	}
	if m.Timeout != 0 {
		t.Errorf("默认超时 = %s，期望 0（不限制）：客户端超时会把「还在跑」误报成失败", m.Timeout)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("默认配置应当可用: %v", err)
	}
}

func TestMoveValidation(t *testing.T) {
	home(t)
	cases := []struct {
		name string
		mut  func(*rolecfg.Move)
		want string
	}{
		{"正常", func(*rolecfg.Move) {}, ""},
		{"超时 1ms", func(m *rolecfg.Move) { m.Timeout = rolecfg.Duration(time.Millisecond) }, "太小"},
		{"超时 30m", func(m *rolecfg.Move) { m.Timeout = rolecfg.Duration(30 * time.Minute) }, ""},
		{"socket 相对路径", func(m *rolecfg.Move) { m.Socket = "hub.sock" }, "绝对路径"},
		{"socket 为空", func(m *rolecfg.Move) { m.Socket = "" }, "不能为空"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := rolecfg.DefaultMove()
			if err != nil {
				t.Fatalf("DefaultMove: %v", err)
			}
			tc.mut(&m)
			err = m.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("应当通过，实际: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误信息应含 %q，实际: %v", tc.want, err)
			}
		})
	}
}

func TestMoveSaveAndLoadRoundTrip(t *testing.T) {
	dir := home(t)
	path := filepath.Join(dir, "move.yaml")

	m, err := rolecfg.DefaultMove()
	if err != nil {
		t.Fatalf("DefaultMove: %v", err)
	}
	m.Timeout = rolecfg.Duration(45 * time.Minute)
	if err := m.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := rolecfg.LoadMove(rolecfg.Options{Path: path})
	if err != nil {
		t.Fatalf("LoadMove: %v", err)
	}
	if got.Config.Socket != m.Socket || got.Config.Timeout != m.Timeout {
		t.Errorf("往返后配置不一致: %+v vs %+v", got.Config, m)
	}
}
