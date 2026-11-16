package setup

// 本文件推出 hub 要绑的 `listen.address`（设计稿 §5.1）。
//
// 契约 §4 要求它是**节点能连到的具体 IP**（不写 0.0.0.0、不写域名），
// 而此前那套部署文档（deploy/README.md，已在 P6 删除）是让人手填——手填正是这一期要消掉的东西。
// 判据取"本机到集群 apiserver 的路由源地址"：apiserver 在集群那一侧，
// 内核为到达它而选出的源地址，就是集群网络看得到的本机地址。
//
// 注意这里**只查路由表，不发包**：UDP 的 Connect 不做握手，没有网络流量。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// defaultDialTimeout 是路由探测的上限：查路由表是毫秒级的事，给 3 秒是为了
// 兜住"域名解析要等 DNS 超时"这种情况。
const defaultDialTimeout = 3 * time.Second

// DeriveListen 推出 hub 要绑的 listen.address。
//
// override 非空即 `--listen` 显式指定的值，直接采用（只校验它是不是合格的监听地址）；
// 否则逐份 kubeconfig 的路由源地址推导。多份 kubeconfig 推出**不同**结果时不猜：
// 那意味着执行机有多张可能的网卡，而"节点能连到哪一张"只有人知道（设计稿 §5.1 第 3 条）。
func DeriveListen(ctx context.Context, apiServers []string, override string, opts Options) (string, error) {
	if s := strings.TrimSpace(override); s != "" {
		if err := validateListenIP(s, "--listen"); err != nil {
			return "", err
		}
		opts.logf("listen.address set to %s from --listen (skipping route derivation)", s)
		return s, nil
	}

	if len(apiServers) == 0 {
		return "", errors.New("cannot derive listen.address: no usable cluster apiserver is available (--kubeconfig was not passed to the derivation step)")
	}

	type pick struct{ apiServer, ip string }
	picks := make([]pick, 0, len(apiServers))
	distinct := make(map[string]struct{}, len(apiServers))
	for _, as := range apiServers {
		ip, err := routeSourceIP(ctx, as, opts)
		if err != nil {
			return "", fmt.Errorf("failed to derive listen.address: %w (or pass --listen <the IP nodes can reach> explicitly)", err)
		}
		picks = append(picks, pick{apiServer: as, ip: ip})
		distinct[ip] = struct{}{}
	}

	if len(distinct) > 1 {
		var b strings.Builder
		for _, p := range picks {
			fmt.Fprintf(&b, "\n  %s → %s", p.apiServer, p.ip)
		}
		return "", fmt.Errorf("route source addresses to the cluster apiservers are inconsistent; not guessing which NIC nodes can reach: %s\n"+
			"specify it explicitly with --listen <IP>", b.String())
	}

	ip := picks[0].ip
	if err := validateListenIP(ip, "address derived from routing"); err != nil {
		return "", fmt.Errorf("%w; override with --listen <IP>", err)
	}
	opts.logf("listen.address derived as %s (local source address of the route to %s)", ip, picks[0].apiServer)
	return ip, nil
}

// routeSourceIP 返回本机到 addr 的源地址。
//
// 用 UDP Connect 而不是 ICMP/HTTP：它只让内核查一次路由表并选定出口网卡，
// 不产生任何报文，因此"集群此刻可不可达"不影响这一步（不可达时 API 调用会先失败，
// 轮不到这里）。
func routeSourceIP(ctx context.Context, apiServer string, opts Options) (string, error) {
	host, port, err := net.SplitHostPort(apiServer)
	if err != nil {
		// 契约里的 apiServer 是 host:port；这里容忍没带端口的写法，补一个默认端口。
		// 端口只影响本次 Dial 的形态（不发包），不影响路由选择。
		host, port = strings.TrimSpace(apiServer), "6443"
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("apiserver address %q has no hostname", apiServer)
	}

	dial := opts.Dial
	if dial == nil {
		d := &net.Dialer{Timeout: dialTimeout(opts)}
		dial = d.DialContext
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout(opts))
	defer cancel()

	conn, err := dial(ctx, "udp", net.JoinHostPort(host, port))
	if err != nil {
		return "", fmt.Errorf("route probe %s: %w", apiServer, err)
	}
	defer func() { _ = conn.Close() }()

	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr == nil || addr.IP == nil {
		return "", fmt.Errorf("route probe %s did not obtain a local source address", apiServer)
	}
	return addr.IP.String(), nil
}

func dialTimeout(opts Options) time.Duration {
	if opts.Timeout > 0 {
		return opts.Timeout
	}
	return defaultDialTimeout
}

// validateListenIP 按契约 §4 的规矩判一个监听地址：必须是 IP 字面量，
// 不能是未指定地址（节点连不上），也不能是回环（只有本机能连）。
//
// how 是"这个值从哪来"，进错误信息——现场最需要的不是"值错了"，而是"哪一步给错了"。
func validateListenIP(ip, how string) error {
	parsed := net.ParseIP(strings.TrimSpace(ip))
	switch {
	case ip == "" || strings.TrimSpace(ip) == "":
		return fmt.Errorf("%s is empty: the hub must bind a specific IP that nodes can reach (contract §4)", how)
	case parsed == nil:
		return fmt.Errorf("%s = %q is not an IP literal: a hostname is resolved separately on each machine, which leaves \"which NIC to bind\" to the resolver (contract §4)", how, ip)
	case parsed.IsUnspecified():
		return fmt.Errorf("%s = %q is an unspecified address (0.0.0.0 / ::): binding to it leaves \"where nodes should connect\" without a definite target (contract §4)", how, ip)
	case parsed.IsLoopback():
		return fmt.Errorf("%s = %q is a loopback address: a hub bound to it is reachable only from this machine (this result appears when the apiserver is also local)", how, ip)
	}
	return nil
}

// logf 在给了 Log 时记一条推导过程；没给就当静默（单测里不需要日志）。
func (o Options) logf(format string, args ...any) {
	if o.Log == nil {
		return
	}
	o.Log.Info(fmt.Sprintf(format, args...))
}
