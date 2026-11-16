//go:build linux

package hub

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// peerUID 在 Linux 上取对端 uid：`SO_PEERCRED` 是内核对这条 unix socket 的断言
// （由内核在 connect 时填好，对端改不了）。
//
// 为什么用 unix.GetsockoptUcred 而不是自己拼 Syscall：结构体布局（pid/uid/gid 的
// 宽度与顺序）是内核 ABI 的一部分，写错不会报错，只会读出一个看起来像 uid 的数字——
// 那正是"鉴权静默失效"的样子。x/sys 是内核 ABI 的既有实现，不该在这里写第二份。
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
		cred *unix.Ucred
		serr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if serr != nil {
		return 0, serr
	}
	return int(cred.Uid), nil
}
