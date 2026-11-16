package cli

import "testing"

// TestClusterHostsFromStripsAgentPort 是真机事故的回归测试（2026-11-15）：
// 在线视图的 Address 是 hub 看到的对端地址，带着 agent 拨号时的临时端口
// （192.168.3.50:57300）。拿它当 SSH 目标，scp 会报 `dest open "57300:/tmp/…"`。
func TestClusterHostsFromStripsAgentPort(t *testing.T) {
	rows := []nodeRow{
		{Name: "cn-1", Address: "192.168.3.50:57300", ClusterKey: "maas"},
		{Name: "cn-2", Address: "192.168.3.51", ClusterKey: "maas"},       // 没有端口：原样
		{Name: "cn-3", Address: "", ClusterKey: "maas"},                   // 没有地址：退回名字
		{Name: "cn-9", Address: "192.168.3.59:1234", ClusterKey: "mlops"}, // 别的集群：不取
	}
	got := clusterHostsFrom(rows, "maas")
	want := []string{"192.168.3.50", "192.168.3.51", "cn-3"}
	if len(got) != len(want) {
		t.Fatalf("wrong machine picked: %v (want %v)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("machine %d should be %q: %v", i, want[i], got)
		}
	}
}

func TestHostOnlyAddrHandlesIPv6AndPlainForms(t *testing.T) {
	cases := map[string]string{
		"192.0.2.1:57300":   "192.0.2.1",
		"192.0.2.1":         "192.0.2.1",
		"cn-1":              "cn-1",
		"[fe80::1]:57300":   "fe80::1",
		"fe80::1":           "fe80::1", // 裸 IPv6 没有可拆的端口，不能截成 "fe80"
		"":                  "",
		" 192.0.2.1:1234  ": "192.0.2.1",
	}
	for in, want := range cases {
		if got := hostOnlyAddr(in); got != want {
			t.Errorf("hostOnlyAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
