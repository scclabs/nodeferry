package schedule

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// 日历文件格式（沿用旧版 deploy/scheduled-ferry 的约定，便于运维迁移）：
//
//	# 覆盖至 2026-12-31            ← 必须有且只能有一行；查询日期超出它即拒绝
//	2026-01-01 holiday 元旦        ← 本该上班但放假
//	2026-02-07 workday 春节补班    ← 本该休息但上班
//
// 规则：
//   - 只写与星期不一致的日子；未列出的日期按星期判定（周一至周五工作，周六日休息）。
//   - 日期必须补零，写成 2026-1-1 会被拒绝。
//   - 标记只认 workday / holiday，出现第三种即拒绝。
//   - 同一天写两遍即拒绝（不能靠"后写覆盖前写"悄悄改掉意图）。
//   - 缺少"覆盖至"、格式不对，或查询日期超出覆盖范围，一律拒绝：宁可不动，不猜。
//   - 以 # 开头的其它行是注释；空行忽略。

// FileCalendar 是从日历文件解析出的 Calendar 实现。
type FileCalendar struct {
	coverUntil time.Time       // 含当天
	exceptions map[string]bool // "2006-01-02" -> true=workday, false=holiday
}

// ParseCalendar 解析日历内容。loc 用于把"覆盖至"当作该时区的当天结束。
func ParseCalendar(r io.Reader, loc *time.Location) (*FileCalendar, error) {
	cal := &FileCalendar{exceptions: map[string]bool{}}
	var coverRaw string
	sc := bufio.NewScanner(r)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			body := strings.TrimSpace(strings.TrimPrefix(line, "#"))
			if rest, ok := strings.CutPrefix(body, "覆盖至"); ok {
				if coverRaw != "" {
					return nil, fmt.Errorf("line %d: duplicate '覆盖至' declaration", lineNo)
				}
				coverRaw = strings.TrimSpace(rest)
			}
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("line %d: want '<YYYY-MM-DD> <holiday|workday> [reason]', got %q", lineNo, line)
		}
		day, err := parseDate(fields[0], loc)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		key := day.Format("2006-01-02")
		if _, dup := cal.exceptions[key]; dup {
			return nil, fmt.Errorf("line %d: date %s appears more than once", lineNo, key)
		}
		switch fields[1] {
		case "workday":
			cal.exceptions[key] = true
		case "holiday":
			cal.exceptions[key] = false
		default:
			return nil, fmt.Errorf("line %d: marker %q must be 'workday' or 'holiday'", lineNo, fields[1])
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read calendar: %w", err)
	}

	if coverRaw == "" {
		return nil, ErrCalendarNoCoverage
	}
	until, err := parseDate(coverRaw, loc)
	if err != nil {
		return nil, fmt.Errorf("'覆盖至' must be YYYY-MM-DD: %w", err)
	}
	cal.coverUntil = until
	return cal, nil
}

// ErrCalendarNoCoverage 表示文件没有声明"覆盖至"。这是硬门槛，不能退化成只看星期。
var ErrCalendarNoCoverage = errors.New("calendar has no '# 覆盖至 YYYY-MM-DD' declaration")

// parseDate 只接受补零的 YYYY-MM-DD，并按给定时区解析为当天零点。
func parseDate(v string, loc *time.Location) (time.Time, error) {
	if len(v) != 10 || v[4] != '-' || v[7] != '-' {
		return time.Time{}, fmt.Errorf("date %q must be YYYY-MM-DD with zero padding", v)
	}
	t, err := time.ParseInLocation("2006-01-02", v, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("date %q is not a valid calendar date: %w", v, err)
	}
	return t, nil
}

// CalendarWarnDays 是日历覆盖截止前的提前预警天数（与 hub 服务端证书 30 天预警对齐）。
const CalendarWarnDays = 30

// CoverageCalendar 是声明了覆盖截止日期的日历可选接口（FileCalendar 实现它）。
type CoverageCalendar interface {
	CoversUntil() time.Time
}

// CoversUntil 返回"覆盖至"的日期（当天零点，配置时区）。
func (c *FileCalendar) CoversUntil() time.Time { return c.coverUntil }

// CalendarDaysRemaining 返回日历距离覆盖截止还剩多少个日历天（0 表示今天是最后一天，
// 负数表示已过期）。若 cal 未实现 CoverageCalendar 或截止时间为零值，返回 ok=false。
func CalendarDaysRemaining(cal Calendar, at time.Time, loc *time.Location) (until time.Time, days int, ok bool) {
	cc, ok := cal.(CoverageCalendar)
	if !ok {
		return time.Time{}, 0, false
	}
	until = cc.CoversUntil()
	if until.IsZero() {
		return time.Time{}, 0, false
	}
	if loc == nil {
		loc = until.Location()
	}
	nowInLoc := at.In(loc)
	today := time.Date(nowInLoc.Year(), nowInLoc.Month(), nowInLoc.Day(), 0, 0, 0, 0, time.UTC)
	untilDay := time.Date(until.In(loc).Year(), until.In(loc).Month(), until.In(loc).Day(), 0, 0, 0, 0, time.UTC)
	return until, int(untilDay.Sub(today) / (24 * time.Hour)), true
}

// IsWorkday 实现 Calendar。查询日期超出覆盖范围返回 ErrCalendarExpired，不猜测。
func (c *FileCalendar) IsWorkday(day time.Time) (bool, error) {
	// 按日期比较，而不是按时刻：覆盖至 12-31 应覆盖 12-31 的全天，不论传入的是几点。
	key := day.Format("2006-01-02")
	if key > c.coverUntil.Format("2006-01-02") {
		return false, ErrCalendarExpired
	}
	if v, ok := c.exceptions[key]; ok {
		return v, nil
	}
	switch day.Weekday() {
	case time.Saturday, time.Sunday:
		return false, nil
	default:
		return true, nil
	}
}
