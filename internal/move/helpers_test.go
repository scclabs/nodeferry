package move

import "strings"

// containsSub 判断某一行里是否出现子串：门禁断言用（判定文案给人看，断言子串足够稳）。
//
// 与 internal/gate 的测试各持一份：那两个包的门禁测试互不依赖，为 6 行 helper 建立
// 跨包测试依赖不划算。
func containsSub(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
