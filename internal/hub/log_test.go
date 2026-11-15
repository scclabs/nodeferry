package hub

import (
	"io"
	"log/slog"
	"testing"
)

// TestNormalizeLogTreatsTypedNilAsDiscard 钉住一个真机崩过的坑。
//
// 现场：`agent install --from-file` 的清单里含执行机自己时，lifecycle 走进程内 hub 签发入网
// 凭据，而 CLI 那条路径没有建日志器（`a.Log` 是 nil 的 `*slog.Logger`）。带类型的 nil 装进
// `logger` 接口后**不等于 nil**，`opts.Log == nil` 判不出来，第一次写日志就 SIGSEGV。
//
// 这里三个用例把边界钉死：无类型 nil、带类型的 nil、真日志器。
func TestNormalizeLogTreatsTypedNilAsDiscard(t *testing.T) {
	if _, ok := normalizeLog(nil).(discardLogger); !ok {
		t.Fatal("无类型 nil 应当归一成丢弃式日志")
	}
	var typedNil *slog.Logger
	if _, ok := normalizeLog(typedNil).(discardLogger); !ok {
		t.Fatal("带类型的 nil（*slog.Logger）应当归一成丢弃式日志——它曾经让 install 崩在这里")
	}
	real := slog.New(slog.NewTextHandler(io.Discard, nil))
	if got := normalizeLog(real); got != logger(real) {
		t.Fatalf("真日志器不该被替换，得到 %T", got)
	}
}
