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
			return nil, errors.New("fake dialer has no source address configured for " + host)
		}
		return stubConn{local: &net.UDPAddr{IP: net.ParseIP(ip), Port: 4242}}, nil
	}
}

func TestDeriveListenFromRoute(t *testing.T) {
	got, err := DeriveListen(context.Background(), []string{"192.0.2.10:6443"},
		"", Options{Dial: dialerFor("192.0.2.5")})
	if err != nil {
		t.Fatalf("derivation should succeed: %v", err)
	}
	if got != "192.0.2.5" {
		t.Errorf("listen.address should be the route source address 192.0.2.5; got %q", got)
	}
}

func TestDeriveListenSameAddressAcrossClusters(t *testing.T) {
	// 两台集群在同一张网卡出去：两种说法其实是一个答案，不该逼人指定 --listen。
	got, err := DeriveListen(context.Background(),
		[]string{"192.0.2.10:6443", "192.0.2.23:6443"},
		"", Options{Dial: dialerFor("192.0.2.5")})
	if err != nil {
		t.Fatalf("with one source address it should be adopted directly: %v", err)
	}
	if got != "192.0.2.5" {
		t.Errorf("got %q", got)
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
		t.Fatal("with two different source addresses it must not guess for you")
	}
	// 错误里必须同时给出两个候选与下一步（--listen），否则现场只能靠猜。
	for _, want := range []string{"192.0.2.5", "198.51.100.5", "--listen"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should contain %q: %v", want, err)
		}
	}
}

func TestDeriveListenOverrideWins(t *testing.T) {
	// --listen 给定时连路由都不查：假拨号器一被调用就失败。
	got, err := DeriveListen(context.Background(), []string{"192.0.2.10:6443"}, "10.0.0.7",
		Options{Dial: func(context.Context, string, string) (net.Conn, error) {
			t.Error("with --listen given, no route probe should be made")
			return nil, errors.New("must not be called")
		}})
	if err != nil {
		t.Fatalf("with a valid --listen it should be adopted directly: %v", err)
	}
	if got != "10.0.0.7" {
		t.Errorf("got %q", got)
	}
}

func TestDeriveListenRejectsBadValues(t *testing.T) {
	cases := map[string]struct{ override, want string }{
		"hostname is not an IP": {"hub.example.com", "is not an IP literal"},
		"unspecified address":   {"0.0.0.0", "unspecified address"},
		"loopback address":      {"127.0.0.1", "loopback address"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := DeriveListen(context.Background(), []string{"192.0.2.10:6443"}, c.override,
				Options{Dial: dialerFor("192.0.2.5")})
			if err == nil {
				t.Fatalf("must return an error")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error should contain %q: %v", c.want, err)
			}
		})
	}
}

func TestDeriveListenRefusesLoopbackRoute(t *testing.T) {
	// apiserver 也在本机（或走 lo）时推导出回环地址：必须拒绝并指路 --listen。
	_, err := DeriveListen(context.Background(), []string{"127.0.0.1:6443"},
		"", Options{Dial: dialerFor("127.0.0.1")})
	if err == nil {
		t.Fatal("a loopback address cannot be used as listen.address")
	}
	for _, want := range []string{"loopback", "--listen"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should contain %q: %v", want, err)
		}
	}
}

func TestDeriveListenNeedsClusters(t *testing.T) {
	if _, err := DeriveListen(context.Background(), nil, "", Options{Dial: dialerFor("192.0.2.5")}); err == nil {
		t.Fatal("with no clusters no address can be derived; must return an error")
	}
}

func TestDeriveListenDialFailureExplains(t *testing.T) {
	_, err := DeriveListen(context.Background(), []string{"192.0.2.10:6443"}, "",
		Options{Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("network is unreachable")
		}})
	if err == nil {
		t.Fatal("must return an error when dialing fails")
	}
	for _, want := range []string{"route probe", "--listen"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should contain %q: %v", want, err)
		}
	}
}
