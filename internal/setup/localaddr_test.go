package setup

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// stubConn 是路由探测的假连接：只回答 LocalAddr，其余方法不会被调用。
//
// 为什么必须假：真拨号要依赖这台机器此刻的路由表（CI 里 192.0.2.0/24 没有出口），
// 而这条判据要断言的恰恰是"内核选出的源地址 → listen.address"这一步。
type stubConn struct{ local net.Addr }

func (c stubConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c stubConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c stubConn) Close() error                     { return nil }
func (c stubConn) LocalAddr() net.Addr              { return c.local }
func (c stubConn) RemoteAddr() net.Addr             { return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 6443} }
func (c stubConn) SetDeadline(time.Time) error      { return nil }
func (c stubConn) SetReadDeadline(time.Time) error  { return nil }
func (c stubConn) SetWriteDeadline(time.Time) error { return nil }

// dialerFor 造一个"到任何地址都返回同一个源地址"的假拨号器。
func dialerFor(ip string) func(context.Context, string, string) (net.Conn, error) {
	return func(context.Context, string, string) (net.Conn, error) {
		return stubConn{local: &net.UDPAddr{IP: net.ParseIP(ip), Port: 4242}}, nil
	}
}

// dialerByHost 按目标主机返回不同的源地址，用来造"多张网卡"的现场。
func dialerByHost(byHost map[string]string) func(context.Context, string, string) (net.Conn, error) {
	return func(_ context.Context, _, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			host = address
		}
		ip, ok := byHost[host]
		if !ok {
			return nil, errors.New("假拨号器没有为 " + host + " 配置源地址")
		}
		return stubConn{local: &net.UDPAddr{IP: net.ParseIP(ip), Port: 4242}}, nil
	}
}

func TestDeriveListenFromRoute(t *testing.T) {
	got, err := DeriveListen(context.Background(), []string{"192.0.2.10:6443"},
		"", Options{Dial: dialerFor("192.0.2.5")})
	if err != nil {
		t.Fatalf("推导应当成功: %v", err)
	}
	if got != "192.0.2.5" {
		t.Errorf("listen.address 应当是路由源地址 192.0.2.5，实际 %q", got)
	}
}

func TestDeriveListenSameAddressAcrossClusters(t *testing.T) {
	// 两台集群在同一张网卡出去：两种说法其实是一个答案，不该逼人指定 --listen。
	got, err := DeriveListen(context.Background(),
		[]string{"192.0.2.10:6443", "192.0.2.23:6443"},
		"", Options{Dial: dialerFor("192.0.2.5")})
	if err != nil {
		t.Fatalf("同一个源地址时应当直接采用: %v", err)
	}
	if got != "192.0.2.5" {
		t.Errorf("实际 %q", got)
	}
}

func TestDeriveListenRefusesAmbiguity(t *testing.T) {
	_, err := DeriveListen(context.Background(),
		[]string{"192.0.2.10:6443", "198.51.100.23:6443"},
		"", Options{Dial: dialerByHost(map[string]string{
			"192.0.2.10":    "192.0.2.5",
			"198.51.100.23": "198.51.100.5",
		})})
	if err == nil {
		t.Fatal("两个不同的源地址时不能替你猜")
	}
	// 错误里必须同时给出两个候选与下一步（--listen），否则现场只能靠猜。
	for _, want := range []string{"192.0.2.5", "198.51.100.5", "--listen"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误里应当出现 %q：%v", want, err)
		}
	}
}

func TestDeriveListenOverrideWins(t *testing.T) {
	// --listen 给定时连路由都不查：假拨号器一被调用就失败。
	got, err := DeriveListen(context.Background(), []string{"192.0.2.10:6443"}, "10.0.0.7",
		Options{Dial: func(context.Context, string, string) (net.Conn, error) {
			t.Error("给了 --listen 就不该再做路由探测")
			return nil, errors.New("不应被调用")
		}})
	if err != nil {
		t.Fatalf("--listen 合法时应当直接采用: %v", err)
	}
	if got != "10.0.0.7" {
		t.Errorf("实际 %q", got)
	}
}

func TestDeriveListenRejectsBadValues(t *testing.T) {
	cases := map[string]struct{ override, want string }{
		"域名不是 IP": {"hub.example.com", "不是 IP 字面量"},
		"未指定地址":   {"0.0.0.0", "未指定地址"},
		"回环地址":    {"127.0.0.1", "回环地址"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := DeriveListen(context.Background(), []string{"192.0.2.10:6443"}, c.override,
				Options{Dial: dialerFor("192.0.2.5")})
			if err == nil {
				t.Fatalf("必须报错")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("错误里应当出现 %q：%v", c.want, err)
			}
		})
	}
}

func TestDeriveListenRefusesLoopbackRoute(t *testing.T) {
	// apiserver 也在本机（或走 lo）时推导出回环地址：必须拒绝并指路 --listen。
	_, err := DeriveListen(context.Background(), []string{"127.0.0.1:6443"},
		"", Options{Dial: dialerFor("127.0.0.1")})
	if err == nil {
		t.Fatal("回环地址不能当 listen.address")
	}
	for _, want := range []string{"回环", "--listen"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误里应当出现 %q：%v", want, err)
		}
	}
}

func TestDeriveListenNeedsClusters(t *testing.T) {
	if _, err := DeriveListen(context.Background(), nil, "", Options{Dial: dialerFor("192.0.2.5")}); err == nil {
		t.Fatal("没有集群时推不出地址，必须报错")
	}
}

func TestDeriveListenDialFailureExplains(t *testing.T) {
	_, err := DeriveListen(context.Background(), []string{"192.0.2.10:6443"}, "",
		Options{Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("network is unreachable")
		}})
	if err == nil {
		t.Fatal("拨号失败时必须报错")
	}
	for _, want := range []string{"路由探测", "--listen"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误里应当出现 %q：%v", want, err)
		}
	}
}
