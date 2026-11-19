package schedule

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// 节点清单格式：每行一个节点名（Kubernetes 节点名，DNS 标签规则）。
//
//	# 测试环境 maas 节点
//	g0007
//	g0008
//
// 规则：
//   - 以 # 开头的行是注释；空行忽略；行首行尾空白忽略。
//   - 每行只能是一个名字，中间不能有空白（写两个名字在一行即拒绝，不做猜测）。
//   - 名字只允许小写字母、数字与 '-'，且以字母或数字开头结尾，长度不超过 63。
//   - 同一名字出现两次即拒绝（不能靠重复写来隐式加权）。
//   - 清单为空即拒绝：空清单意味着调度会"收敛"一切，等于静默关闭，必须显式报错。
//
// 节点名是用户可读的标识；归属比较与 machineId 的对应由 hub 完成，这里只解析文本。

var nodeNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ParseNodeList 解析节点清单，返回按出现顺序排列的节点名。
func ParseNodeList(r io.Reader) ([]string, error) {
	var names []string
	seen := map[string]int{}
	sc := bufio.NewScanner(r)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.ContainsAny(line, " \t") {
			return nil, fmt.Errorf("line %d: %q holds more than one name (one node name per line)", lineNo, line)
		}
		if !nodeNamePattern.MatchString(line) {
			return nil, fmt.Errorf("line %d: %q is not a valid node name (lowercase letters, digits and '-', at most 63 characters)", lineNo, line)
		}
		if first, dup := seen[line]; dup {
			return nil, fmt.Errorf("line %d: node %q already listed at line %d", lineNo, line, first)
		}
		seen[line] = lineNo
		names = append(names, line)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read node list: %w", err)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("node list is empty: an empty list would make the scheduler do nothing silently")
	}
	return names, nil
}
