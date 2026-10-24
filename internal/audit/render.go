package audit

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Format 是输出格式。
type Format string

const (
	// FormatText 是人类可读输出（默认）。
	FormatText Format = "text"
	// FormatJSON 是给监控/CI 消费的结构化输出。
	FormatJSON Format = "json"
)

// meta 是 JSON 输出里附带的环境信息，便于事后定位"这是哪次、在哪台机器上采集的"。
type meta struct {
	CollectedAt string   `json:"collectedAt"`
	Host        string   `json:"host"`
	Clusters    []string `json:"clusters"`
	Nodes       int      `json:"nodes"`
	// CollectMS 是整轮采集耗时（毫秒）：巡检变慢时能从告警数据里直接看出来。
	CollectMS int64 `json:"collectMs"`
}

type jsonReport struct {
	Meta     meta   `json:"meta"`
	Report   Report `json:"report"`
	Failed   bool   `json:"failed"`
	Warnings bool   `json:"hasWarnings"`
}

// Render 输出巡检结果。
//
// quiet 只影响 text 格式：只打印 WARN/FAIL，便于定时任务日志不被 OK 淹没。
func Render(w io.Writer, st *State, rep Report, format Format, quiet bool) error {
	switch format {
	case FormatJSON:
		return renderJSON(w, st, rep)
	case FormatText, "":
		return renderText(w, st, rep, quiet)
	default:
		return fmt.Errorf("未知输出格式 %q（text/json）", format)
	}
}

func renderJSON(w io.Writer, st *State, rep Report) error {
	m := meta{CollectedAt: st.CollectedAt.Format("2006-01-02T15:04:05Z07:00"), Host: st.Local.Hostname, Nodes: len(st.Nodes),
		CollectMS: st.CollectElapsed.Milliseconds()}
	for _, c := range st.Clusters {
		m.Clusters = append(m.Clusters, c.Name)
	}
	out := jsonReport{Meta: m, Report: rep, Failed: rep.HasFailure(), Warnings: rep.Summary.Warn > 0}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func renderText(w io.Writer, st *State, rep Report, quiet bool) error {
	fmt.Fprintf(w, "nodeferry audit  %s @ %s\n", st.CollectedAt.Format("2006-01-02 15:04:05"), st.Local.Hostname)
	fmt.Fprintf(w, "集群: ")
	names := make([]string, 0, len(st.Clusters))
	for _, c := range st.Clusters {
		names = append(names, fmt.Sprintf("%s(%s)", c.Name, short(c.Spec.CAFingerprint)))
	}
	fmt.Fprintf(w, "%s   节点: %d 台\n", strings.Join(names, " "), len(st.Nodes))

	// 按检查分组输出（保持 DefaultChecks 的顺序）。
	order := []string{}
	grouped := map[string][]Finding{}
	for _, f := range rep.Findings {
		if _, ok := grouped[f.Check]; !ok {
			order = append(order, f.Check)
		}
		grouped[f.Check] = append(grouped[f.Check], f)
	}
	for _, id := range order {
		printed := 0
		var head bool
		for _, f := range grouped[id] {
			if quiet && f.Level == LevelOK {
				continue
			}
			if !head {
				fmt.Fprintf(w, "\n--- %s ---\n", id)
				head = true
			}
			target := f.Target
			if target != "" {
				target = target + " "
			}
			fmt.Fprintf(w, "  [%-4s] %s%s\n", f.Level.String(), target, f.Message)
			printed++
		}
		_ = printed
	}
	fmt.Fprintf(w, "\n== 巡检汇总: OK=%d WARN=%d FAIL=%d ==\n", rep.Summary.OK, rep.Summary.Warn, rep.Summary.Fail)
	return nil
}
