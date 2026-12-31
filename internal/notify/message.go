package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// 企业微信 markdown 正文上限（UTF-8 字节）。
	wecomContentLimit = 4096
	// 飞书请求体上限。
	feishuBodyLimit = 20 << 10

	reasonLimit  = 200
	trailerSpace = 80 // 给"另有 N 台未列出"留的字节
)

func title(e Event) string {
	if e.Test {
		return "nodeferry 通知测试（test message）"
	}
	return fmt.Sprintf("nodeferry 节点切换结束：%s → %s", e.From, e.To)
}

// render 生成不超过 limit 字节的正文行。超长时按"失败、未知、跳过、已切换"的顺序保留，
// 其余只给台数；完整明细在落盘事件里。
func render(e Event, limit int) []string {
	if e.Test {
		return []string{"收到本条即表示该通道配置可用 · " + e.Time.Format(time.RFC3339)}
	}
	trigger := "人工触发"
	if e.Trigger == TriggerScheduler {
		trigger = "定时触发"
	}
	summary := fmt.Sprintf("已切换 %d · 失败 %d · 跳过 %d", e.Count(Switched), e.Count(Failed), e.Count(Skipped))
	if n := e.Count(Unknown); n > 0 {
		summary += fmt.Sprintf(" · 结果未知 %d", n)
	}
	if n := e.Count(Unchanged); n > 0 {
		summary += fmt.Sprintf(" · 无变化 %d", n)
	}
	lines := []string{
		fmt.Sprintf("批次 %s · %s · %s", e.Batch.ID, trigger, e.Time.Format(time.RFC3339)),
		summary,
	}
	used := len(strings.Join(lines, "\n"))
	budget := limit - trailerSpace
	omitted, full := 0, false

	for _, sec := range []struct {
		result Result
		head   string
	}{{Failed, "失败："}, {Unknown, "结果未知："}, {Skipped, "跳过："}, {Switched, "已切换："}} {
		opened := false
		for _, n := range e.Nodes {
			if n.Result != sec.result {
				continue
			}
			item, sep := "- "+n.Name, "\n"
			if sec.result == Switched {
				item, sep = n.Name, "、"
			} else if reason := clip(n.Reason); reason != "" {
				item += "：" + reason
			}
			cost := len(sep) + len(item)
			if !opened {
				cost = 1 + len(sec.head) + 1 + len(item)
			}
			if full || used+cost > budget {
				full = true
				omitted++
				continue
			}
			used += cost
			switch {
			case !opened:
				lines = append(lines, sec.head, item)
				opened = true
			case sec.result == Switched:
				lines[len(lines)-1] += sep + item
			default:
				lines = append(lines, item)
			}
		}
	}
	if omitted > 0 {
		lines = append(lines, fmt.Sprintf("另有 %d 台未列出", omitted))
	}
	return lines
}

// clip 取原因的首行并按字节截断（不切开字符）；"<@" 拆开，避免原因文本在企业微信里变成 @ 人。
func clip(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	s = strings.ReplaceAll(s, "<@", "< @")
	if len(s) <= reasonLimit {
		return s
	}
	cut := reasonLimit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func wecomBody(e Event) ([]byte, error) {
	head := "**" + title(e) + "**"
	lines := render(e, wecomContentLimit-len(head)-1)
	return encode(map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]string{"content": head + "\n" + strings.Join(lines, "\n")},
	})
}

func feishuBody(e Event, secret string, now time.Time) ([]byte, error) {
	// JSON 结构与转义会让请求体大于正文，超限就收窄正文重排。
	for limit := 12 << 10; ; limit /= 2 {
		var content [][]map[string]string
		for _, line := range render(e, limit) {
			content = append(content, []map[string]string{{"tag": "text", "text": line}})
		}
		msg := map[string]any{
			"msg_type": "post",
			"content": map[string]any{"post": map[string]any{"zh_cn": map[string]any{
				"title": title(e), "content": content,
			}}},
		}
		if secret != "" {
			msg["timestamp"], msg["sign"] = feishuSign(secret, now.Unix())
		}
		body, err := encode(msg)
		if err != nil || len(body) <= feishuBodyLimit || limit < 1024 {
			return body, err
		}
	}
}

func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
