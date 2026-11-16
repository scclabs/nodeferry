//go:build darwin

package hub

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// peerUID 在 macOS 上取对端 uid：`LOCAL_PEERCRED`（`SOL_LOCAL`）。
//
// 语义与 Linux 的 SO_PEERCRED 一样——内核在连接建立时填好对端凭据，对端改不了；
// 返回的是 `xucred`（uid + 组列表），这里只需要 uid。
// 平台差异由 x/sys/unix 吸收，本函数不重复实现结构体布局（理由同 linux 那份）。
func peerUID(conn net.Conn) (int, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, fmt.Errorf("connection is not a unix socket (%T): the submit plane is only reachable via unix socket", conn)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		cred *unix.Xucred
		serr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, serr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if serr != nil {
		return 0, serr
	}
	return int(cred.Uid), nil
}
