package schedule

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func parseCal(t *testing.T, content string) (*FileCalendar, error) {
	t.Helper()
	return ParseCalendar(strings.NewReader(content), shanghai)
}

const validCal = `# 节假日 / 调休日历
# 覆盖至 2026-12-31
2026-01-01 holiday 元旦
2026-10-10 workday 国庆调休补班
`

func TestParseCalendarValid(t *testing.T) {
	cal, err := parseCal(t, validCal)
	if err != nil {
		t.Fatalf("valid calendar should parse: %v", err)
	}
	if got := cal.CoversUntil().Format("2006-01-02"); got != "2026-12-31" {
		t.Fatalf("coverage should be 2026-12-31, got %s", got)
	}
}

// 缺少"覆盖至"是硬门槛：不能退化成只看星期。
func TestParseCalendarRequiresCoverage(t *testing.T) {
	_, err := parseCal(t, "2026-01-01 holiday 元旦\n")
	if !errors.Is(err, ErrCalendarNoCoverage) {
		t.Fatalf("missing 覆盖至 must be rejected, got %v", err)
	}
}

func TestParseCalendarRejectsBadCoverage(t *testing.T) {
	for _, content := range []string{
		"# 覆盖至 2026-1-31\n", // 不补零
		"# 覆盖至 soon\n",
		"# 覆盖至 2026-12-31\n# 覆盖至 2027-12-31\n", // 重复声明
	} {
		if _, err := parseCal(t, content); err == nil {
			t.Errorf("should reject %q", content)
		}
	}
}

func TestParseCalendarRejectsBadDates(t *testing.T) {
	for _, line := range []string{
		"2026-1-1 holiday 元旦", // 不补零（旧版明确拒绝）
		"2026/01/01 holiday",  // 分隔符错误
		"2026-02-30 holiday",  // 不存在的日期
		"2026-01-01",          // 缺标记
	} {
		content := "# 覆盖至 2026-12-31\n" + line + "\n"
		if _, err := parseCal(t, content); err == nil {
			t.Errorf("should reject line %q", line)
		}
	}
}

func TestParseCalendarRejectsUnknownMarker(t *testing.T) {
	content := "# 覆盖至 2026-12-31\n2026-01-01 closed 元旦\n"
	if _, err := parseCal(t, content); err == nil {
		t.Fatal("marker other than workday/holiday must be rejected")
	}
}

// 同一天写两遍即拒绝，不能靠后写覆盖前写。
func TestParseCalendarRejectsDuplicateDate(t *testing.T) {
	content := "# 覆盖至 2026-12-31\n2026-01-01 holiday 元旦\n2026-01-01 workday 误写\n"
	if _, err := parseCal(t, content); err == nil {
		t.Fatal("duplicate date must be rejected")
	}
}

func TestIsWorkdayFollowsWeekdayByDefault(t *testing.T) {
	cal, err := parseCal(t, validCal)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"2026-11-19": true,  // 周四：未列出，按星期 → 工作日
		"2026-11-21": false, // 周六
		"2026-11-22": false, // 周日
	}
	for day, want := range cases {
		d, _ := time.ParseInLocation("2006-01-02", day, shanghai)
		got, err := cal.IsWorkday(d)
		if err != nil || got != want {
			t.Errorf("%s: got %v err=%v, want %v", day, got, err, want)
		}
	}
}

// 例外日覆盖星期：元旦（周四）放假；10-10（周六）补班。
func TestIsWorkdayExceptionsOverrideWeekday(t *testing.T) {
	cal, err := parseCal(t, validCal)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"2026-01-01": false, // 周四但 holiday
		"2026-10-10": true,  // 周六但 workday
	}
	for day, want := range cases {
		d, _ := time.ParseInLocation("2006-01-02", day, shanghai)
		got, err := cal.IsWorkday(d)
		if err != nil || got != want {
			t.Errorf("%s: got %v err=%v, want %v", day, got, err, want)
		}
	}
}

// 覆盖至 12-31 应覆盖 12-31 全天，不论传入的时刻。
func TestIsWorkdayCoverageIsByDateNotInstant(t *testing.T) {
	cal, err := parseCal(t, validCal)
	if err != nil {
		t.Fatal(err)
	}
	lateOnLastDay := time.Date(2026, 12, 31, 23, 59, 0, 0, shanghai)
	if _, err := cal.IsWorkday(lateOnLastDay); err != nil {
		t.Fatalf("31 日任意时刻都应在覆盖内: %v", err)
	}
}

// 2027-01-01 不在覆盖内：必须拒绝，不得猜成普通工作日（旧版的核心教训）。
func TestIsWorkdayRejectsBeyondCoverage(t *testing.T) {
	cal, err := parseCal(t, validCal)
	if err != nil {
		t.Fatal(err)
	}
	d := time.Date(2027, 1, 1, 10, 0, 0, 0, shanghai)
	if _, err := cal.IsWorkday(d); !errors.Is(err, ErrCalendarExpired) {
		t.Fatalf("2027-01-01 must be refused as expired, got %v", err)
	}
}

// FileCalendar 必须满足 Calendar 接口，并能直接驱动 Desired。
func TestFileCalendarDrivesDesired(t *testing.T) {
	cal, err := parseCal(t, validCal)
	if err != nil {
		t.Fatal(err)
	}
	w := mustWindow("07:00", "20:00")
	// 2026-01-01 元旦（周四）窗口内 → off
	got, err := Desired(time.Date(2026, 1, 1, 12, 0, 0, 0, shanghai), shanghai, w, cal)
	if err != nil || got != TargetOff {
		t.Fatalf("元旦窗口内应为 off: got %s err=%v", got, err)
	}
	// 2026-10-10 补班（周六）窗口内 → work
	got, err = Desired(time.Date(2026, 10, 10, 12, 0, 0, 0, shanghai), shanghai, w, cal)
	if err != nil || got != TargetWork {
		t.Fatalf("补班周六窗口内应为 work: got %s err=%v", got, err)
	}
	// 2027-01-04 超出覆盖 → 错误，调用方按 guard_failed 处理
	_, err = Desired(time.Date(2027, 1, 4, 12, 0, 0, 0, shanghai), shanghai, w, cal)
	if !errors.Is(err, ErrCalendarExpired) {
		t.Fatalf("超出覆盖必须返回错误: %v", err)
	}
}
