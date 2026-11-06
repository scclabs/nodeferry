package move

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/config"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func slowStep(d time.Duration) Step {
	return Step{ID: "slow", Do: func(ctx context.Context, s *Session) error {
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
}

// TestStepTimeoutFromOptionsBeatsConfig：命令行显式给的 --step-timeout 必须压过配置。
func TestStepTimeoutFromOptionsBeatsConfig(t *testing.T) {
	cfg := config.Default()
	cfg.Move.StepTimeout = config.Duration(time.Hour) // 配置里放一个很大的上限
	d := 20 * time.Millisecond
	s := &Session{Cfg: cfg, Log: quietLogger(), Opts: Options{StepTimeout: &d}}

	err := s.runStepLimited(context.Background(), slowStep(2*time.Second))
	if err == nil {
		t.Fatal("应当被显式 --step-timeout 掐断，实际没有")
	}
	if !strings.Contains(err.Error(), "超过 stepTimeout") {
		t.Fatalf("错误信息应点名 stepTimeout，实际: %v", err)
	}
}

// TestStepTimeoutZeroOverridesConfig：`--step-timeout 0` 是"明确不限"，
// 必须能关掉配置里的上限。这正是 Options.StepTimeout 用指针而不是用 0 当哨兵的原因——
// 用 0 当"没指定"的话，这个用法没法表达。
func TestStepTimeoutZeroOverridesConfig(t *testing.T) {
	cfg := config.Default()
	cfg.Move.StepTimeout = config.Duration(time.Millisecond) // 配置里放一个极小的上限
	zero := time.Duration(0)
	s := &Session{Cfg: cfg, Log: quietLogger(), Opts: Options{StepTimeout: &zero}}

	if err := s.runStepLimited(context.Background(), slowStep(50*time.Millisecond)); err != nil {
		t.Fatalf("显式 0 应当表示不限，不该掐断，实际: %v", err)
	}
}

// TestStepTimeoutNilFallsBackToConfig：没写旗标时取配置（默认 0 = 不限）。
func TestStepTimeoutNilFallsBackToConfig(t *testing.T) {
	t.Run("配置有上限则生效", func(t *testing.T) {
		cfg := config.Default()
		cfg.Move.StepTimeout = config.Duration(10 * time.Millisecond)
		s := &Session{Cfg: cfg, Log: quietLogger()} // Options.StepTimeout 为 nil
		s.Opts.StepTimeout = nil
		if err := s.runStepLimited(context.Background(), slowStep(time.Second)); err == nil {
			t.Fatal("应当取配置的上限并掐断")
		}
	})

	t.Run("配置不限则不掐断", func(t *testing.T) {
		cfg := config.Default() // 默认 stepTimeout = 0
		s := &Session{Cfg: cfg, Log: quietLogger()}
		s.Opts.StepTimeout = nil
		if err := s.runStepLimited(context.Background(), slowStep(20*time.Millisecond)); err != nil {
			t.Fatalf("配置默认不限，不该掐断，实际: %v", err)
		}
	})
}
