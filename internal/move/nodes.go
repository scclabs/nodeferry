package move

import (
	"fmt"
	"strings"
)

// ParseNodeList 解析节点列表文件——批量迁移唯一的输入形式。
//
// 格式刻意保持最朴素：**每行一个 IP 或 node 名**，`#` 之后是注释，空行忽略；
// 行内的空白与逗号也容忍（从终端、表格或文档里粘出来的列表不必先手工清洗）。
//
// 为什么批量用文件而不是把 `--node` 写很多次：一次动十几台是不可逆作业，输入必须**能先看一眼、
// 能进版本库、能被别人复核**，而一长串命令行参数三样都做不到。列表文件也让"先 --plan 预检、
// 再真实执行"用的是同一份输入，不会因为重新敲一遍而抄错机器。
//
// 返回顺序就是文件里的顺序：批量执行按这个顺序一台一台来，日志与结果表都可预期。
func ParseNodeList(data []byte) ([]string, error) {
	var nodes []string
	seen := make(map[string]bool)
	for i, raw := range strings.Split(string(data), "\n") {
		line := raw
		if j := strings.IndexByte(line, '#'); j >= 0 {
			line = line[:j]
		}
		for _, tok := range strings.FieldsFunc(line, func(r rune) bool {
			return r == ' ' || r == '\t' || r == ',' || r == '\r'
		}) {
			if bad := invalidNodeChars(tok); bad != "" {
				return nil, fmt.Errorf("第 %d 行 %q 不是合法的节点标识（只允许 IP 或 node 名，可用字符：字母、数字、. - _ :）",
					i+1, tok)
			}
			if seen[tok] {
				continue // 重复项按第一次出现的位置去掉：批量本身幂等，重复只会白跑一趟
			}
			seen[tok] = true
			nodes = append(nodes, tok)
		}
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("列表里没有任何节点（每行一个 IP 或 node 名，# 开头是注释）")
	}
	return nodes, nil
}

func invalidNodeChars(tok string) string {
	for _, r := range tok {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case r == '.' || r == '-' || r == '_' || r == ':':
		default:
			return string(r)
		}
	}
	return ""
}
