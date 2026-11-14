//go:build !linux && !darwin

package hub

import (
	"fmt"
	"net"
	"runtime"
)

// peerUID 在不支持的平台上**拒绝**，而不是放行。
//
// 为什么不做"降级成只看文件权限"：那会让同一份配置在不同平台上安全性不同，
// 而差别只有读代码才知道。提交面的鉴权是两种机制合起来成立的（socket 0600 +
// 内核 uid 断言），少一半就不该启动——本仓库的其他平台相关能力（如 nodefacts 的
// 若干读取）也是这个口径：不支持就明说。
func peerUID(net.Conn) (int, error) {
	return 0, fmt.Errorf("本机提交面的 uid 鉴权由内核提供（Linux SO_PEERCRED / macOS LOCAL_PEERCRED），"+
		"当前平台 %s 上没有实现：请让 hub 跑在 Linux（生产）或 macOS（开发）上", runtime.GOOS)
}
