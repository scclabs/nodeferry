package actions

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/nodeio"
)

// prepFixture 是"跑 prep 的一台假节点"：复用 actions_test.go 的 fakeNode（临时根 + 命令表），
// 只多记一件事——每条命令被调了几次。
//
// 为什么不给 fakeNode 加字段：那个类型是多个测试文件共用的现场，本任务只允许新增 prep 文件，
// 改它就会跟并行开发的人互相踩。所以这里用最小包装（复刻那三个字段，只把 Run 换成"先记账再转发"）。
type prepFixture struct {
	*fakeNode
	env *nodeio.Env
	// calls 记命令行的调用次数。很多断言问的不是"输出了什么"，而是"到底动没动手"
	// （swapoff / systemctl restart containerd 这类），只靠输出看不出来。
	calls map[string]int
}

func newPrepFixture(t *testing.T) *prepFixture {
	t.Helper()
	n := newFakeNode(t)
	f := &prepFixture{fakeNode: n, calls: map[string]int{}}
	f.env = &nodeio.Env{Env: &nodefacts.Env{
		Root: n.root,
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			line := strings.TrimSpace(name + " " + strings.Join(args, " "))
			f.calls[line]++
			out, ok := n.cmds[line]
			if !ok {
				return "", &execNotFound{name: name}
			}
			return out, nil
		},
		LookPath: func(name string) (string, error) {
			if p, ok := n.paths[name]; ok {
				return p, nil
			}
			return "", &execNotFound{name: name}
		},
	}}
	// 两个跑命令的接缝指向同一份假命令表（见 actions_test.go 的同款说明）。
	f.env.CaptureRun = f.env.Run
	f.healthyNode()
	return f
}

// healthyNode 登记一台"已经准备好了"的节点会给出的命令输出：swap 已关、主机名可解析、
// 需要跑的维护命令都在。造故障的用例直接覆盖或删除表里的条目（fakeNode.cmds 同包可见）。
func (f *prepFixture) healthyNode() {
	f.cmd("hostname", "gpu-1\n")
	f.cmd("getent hosts gpu-1", "127.0.0.1 gpu-1\n")
	f.cmd("swapon --show=NAME --noheadings", "")
	f.cmd("swapoff -a", "")
	f.hasPath("swapon", "/sbin/swapon")
	for _, line := range []string{
		"modprobe overlay",
		"modprobe br_netfilter",
		"modprobe nf_conntrack",
		"modprobe nft_ct",
		"modprobe dummy numdummies=0",
		"sysctl --system",
		"timedatectl set-ntp true",
		"systemctl restart containerd",
	} {
		f.cmd(line, "")
	}
}

func (f *prepFixture) deps() Deps {
	return Deps{Node: f.env, Host: "192.0.2.31", ToolsDir: "/var/lib/nodeferry/tools"}
}

func (f *prepFixture) run(args contract.PrepArgs) contract.PrepResult {
	f.t.Helper()
	res, err := Prep(context.Background(), f.deps(), args)
	if err != nil {
		f.t.Fatalf("prep should not fail: %v", err)
	}
	return res
}

func (f *prepFixture) count(line string) int { return f.calls[line] }

func (f *prepFixture) content(path string) string {
	f.t.Helper()
	data, ok := f.env.ReadFile(path)
	if !ok {
		f.t.Fatalf("cannot read %s on the node", path)
	}
	return string(data)
}

// backups 返回 /etc/containerd 下的 config.toml 备份**文件名**（nodefacts.Glob 只给条目名）。
func (f *prepFixture) backups() []string {
	return f.env.Glob("/etc/containerd/config.toml.bak-*")
}

func prepAssertList(t *testing.T, name string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s wrong\ngot: %q\nwant: %q", name, got, want)
	}
}

func prepAssertHas(t *testing.T, name string, got []string, want string) {
	t.Helper()
	if !slices.Contains(got, want) {
		t.Fatalf("%s should contain %q\ngot: %q", name, want, got)
	}
}

func prepAssertNotHas(t *testing.T, name string, got []string, unwanted string) {
	t.Helper()
	if slices.Contains(got, unwanted) {
		t.Fatalf("%s should not contain %q\ngot: %q", name, unwanted, got)
	}
}

// TestPrepModulesSysctlDirsAndNilRuntime 钉住 prep 的前六步与"Runtime 为空什么都不动"。
// 期望值全部写死（不看实现里那几个常量），否则改错一个字测试照样绿。
func TestPrepModulesSysctlDirsAndNilRuntime(t *testing.T) {
	f := newPrepFixture(t)
	res := f.run(contract.PrepArgs{})

	wantModules := "overlay\nbr_netfilter\nnf_conntrack\nnft_ct\ndummy\n"
	if got := f.content(prepModulesLoadPath); got != wantModules {
		t.Fatalf("%s content wrong\ngot: %q\nwant: %q", prepModulesLoadPath, got, wantModules)
	}

	// 每个模块单独一条 modprobe（绝不 sh -c），dummy 那条必须带 numdummies=0。
	for _, line := range []string{
		"modprobe overlay",
		"modprobe br_netfilter",
		"modprobe nf_conntrack",
		"modprobe nft_ct",
		"modprobe dummy numdummies=0",
	} {
		if n := f.count(line); n != 1 {
			t.Fatalf("%q should be called once, got %d", line, n)
		}
	}

	// 内核参数：键与值逐项照抄旧脚本（顺带钉住注释行也在）。
	wantSysctl := "# node join settings (aligned with kubespray preinstall)\n" +
		"net.ipv4.ip_forward = 1\n" +
		"net.bridge.bridge-nf-call-iptables = 1\n" +
		"net.bridge.bridge-nf-call-arptables = 1\n" +
		"net.bridge.bridge-nf-call-ip6tables = 1\n" +
		"# kubelet protectKernelDefaults: true enforces the following 6 items\n" +
		"kernel.keys.root_maxbytes = 25000000\n" +
		"kernel.keys.root_maxkeys = 1000000\n" +
		"kernel.panic = 10\n" +
		"kernel.panic_on_oops = 1\n" +
		"vm.overcommit_memory = 1\n" +
		"vm.panic_on_oom = 0\n" +
		"fs.inotify.max_user_instances = 8192\n"
	if got := f.content(prepSysctlPath); got != wantSysctl {
		t.Fatalf("%s content wrong\ngot:\n%s\nwant:\n%s", prepSysctlPath, got, wantSysctl)
	}
	if n := f.count("sysctl --system"); n != 1 {
		t.Fatalf("sysctl --system should be called once, got %d", n)
	}
	if n := f.count("timedatectl set-ntp true"); n != 1 {
		t.Fatalf("timedatectl set-ntp true should be called once, got %d", n)
	}

	// swap 关着：不许碰 swapoff，也不许新建 /etc/fstab。
	if n := f.count("swapoff -a"); n != 0 {
		t.Fatalf("swapoff -a must not be called while swap is off, got %d", n)
	}
	if f.env.FileExists(prepFstabPath) {
		t.Fatalf("%s must not be created or changed while swap is off", prepFstabPath)
	}

	for _, dir := range []string{
		"/opt/cni/bin",
		"/etc/cni/net.d",
		"/var/lib/cni",
		"/etc/kubernetes/manifests",
		"/etc/nginx",
		"/etc/containerd",
	} {
		if !f.env.DirExists(dir) {
			t.Fatalf("%s should have been created", dir)
		}
	}

	// Runtime 为空 = 本批次不带运行时配置：containerd 配置一个字节都不动，也不重启。
	if f.env.FileExists(prepContainerdConfigPath) {
		t.Fatalf("%s must not be written when Runtime is empty", prepContainerdConfigPath)
	}
	if got := f.backups(); len(got) != 0 {
		t.Fatalf("no backup should exist when Runtime is empty, got %q", got)
	}
	if n := f.count("systemctl restart containerd"); n != 0 {
		t.Fatalf("containerd must not restart when Runtime is empty, got %d", n)
	}
	if res.ContainerdRestarted {
		t.Fatal("ContainerdRestarted must be false when Runtime is empty")
	}

	prepAssertList(t, "Applied", res.Applied, []string{
		"/etc/modules-load.d/k8s.conf (wrote 5 module names and loaded them with modprobe)",
		"/etc/sysctl.d/99-kubernetes-cri.conf (wrote kernel parameters and applied them with sysctl --system)",
		"timedatectl set-ntp true (enabled NTP time sync)",
		"/opt/cni/bin (directory created)",
		"/etc/cni/net.d (directory created)",
		"/var/lib/cni (directory created)",
		"/etc/kubernetes/manifests (directory created)",
		"/etc/nginx (directory created)",
		"/etc/containerd (directory created)",
	})
	prepAssertList(t, "Skipped", res.Skipped, []string{
		"/proc/swaps (swap is off, nothing to do)",
		"/etc/hosts (hostname gpu-1 already resolves)",
		"/etc/containerd/config.toml (no runtime config issued this time, left as is)",
	})
}

// TestPrepSecondRunIsIdempotent 钉住"重发只产生同样的结果"：第二遍不再写、不再重启，
// 但 modprobe 这类无副作用的命令照跑（模块可能被卸载过）。
func TestPrepSecondRunIsIdempotent(t *testing.T) {
	f := newPrepFixture(t)
	const desired = "version = 3\n[plugins]\n  foo = 1\n"
	rt := contract.RuntimeConfig{ConfigTOML: []byte(desired)}

	first := f.run(contract.PrepArgs{Runtime: &rt})
	if !first.ContainerdRestarted {
		t.Fatal("first run wrote config.toml; ContainerdRestarted should be true")
	}
	if n := f.count("systemctl restart containerd"); n != 1 {
		t.Fatalf("first run should restart containerd once, got %d", n)
	}
	if got := f.content(prepContainerdConfigPath); got != desired {
		t.Fatalf("written content wrong: %q", got)
	}

	second := f.run(contract.PrepArgs{Runtime: &rt})
	if second.ContainerdRestarted {
		t.Fatal("second run content is identical; containerd must not restart")
	}
	if n := f.count("systemctl restart containerd"); n != 1 {
		t.Fatalf("second run must not restart containerd again, total %d", n)
	}
	if n := f.count("modprobe nf_conntrack"); n != 2 {
		t.Fatalf("modprobe should run every time (modules may have been unloaded), total %d", n)
	}
	prepAssertList(t, "second run Applied", second.Applied, []string{
		"timedatectl set-ntp true (enabled NTP time sync)",
	})
	prepAssertHas(t, "second run Skipped", second.Skipped, "/etc/containerd/config.toml (content identical, not changed)")
	prepAssertHas(t, "second run Skipped", second.Skipped, "/etc/modules-load.d/k8s.conf (content identical, modules already loaded)")
	prepAssertHas(t, "second run Skipped", second.Skipped, "/etc/sysctl.d/99-kubernetes-cri.conf (content identical, re-applied with sysctl --system)")
	prepAssertHas(t, "second run Skipped", second.Skipped, "/opt/cni/bin (directory already exists)")
}

// TestPrepSwapOnCommentsFstab 钉住"swap 开着才动"：swapoff -a 被调用一次，
// fstab 里的 swap 行被加前缀、非 swap 行与已注释行一字不动。
func TestPrepSwapOnCommentsFstab(t *testing.T) {
	f := newPrepFixture(t)
	f.cmd("swapon --show=NAME --noheadings", "/dev/sda2\n")
	f.write(prepFstabPath, "# /etc/fstab\nUUID=swap-1 none swap sw 0 0\n# UUID=swap-2 none swap sw 0 0\n/dev/sda1 / ext4 defaults 0 0\n")

	res := f.run(contract.PrepArgs{})
	if n := f.count("swapoff -a"); n != 1 {
		t.Fatalf("swap is on; swapoff -a should be called once, got %d", n)
	}
	want := "# /etc/fstab\n# UUID=swap-1 none swap sw 0 0\n# UUID=swap-2 none swap sw 0 0\n/dev/sda1 / ext4 defaults 0 0\n"
	if got := f.content(prepFstabPath); got != want {
		t.Fatalf("%s content wrong\ngot: %q\nwant: %q", prepFstabPath, got, want)
	}
	prepAssertHas(t, "Applied", res.Applied, "/etc/fstab (ran swapoff -a, swap lines commented out)")

	// 第二遍：事实仍说 swap 开着（假节点不因 swapoff 改变输出），但已注释的行不许再加一层前缀。
	second := f.run(contract.PrepArgs{})
	if got := f.content(prepFstabPath); got != want {
		t.Fatalf("%s changed after rerun\ngot: %q\nwant: %q", prepFstabPath, got, want)
	}
	prepAssertHas(t, "second run Skipped", second.Skipped, "/etc/fstab (ran swapoff -a, no swap lines to comment out)")
}

// TestPrepSwapOffLeavesEverythingAlone 钉住"关着就什么都不做"的两条判据路径。
func TestPrepSwapOffLeavesEverythingAlone(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(f *prepFixture)
		wantNote string
		wantOff  int
	}{
		{
			name:     "swapon reports 0 devices",
			setup:    func(f *prepFixture) {},
			wantNote: "/proc/swaps (swap is off, nothing to do)",
		},
		{
			name: "no swapon command, and /proc/swaps is unreadable too",
			setup: func(f *prepFixture) {
				delete(f.paths, "swapon")
			},
			wantNote: "/proc/swaps (cannot read swap state, treated as off (not changed))",
		},
		{
			name: "no swapon command; fall back to /proc/swaps to detect swap on",
			setup: func(f *prepFixture) {
				delete(f.paths, "swapon")
				f.write(prepProcSwapsPath, "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n/dev/sda2                               partition\t1048572\t0\t-2\n")
			},
			wantOff: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrepFixture(t)
			tc.setup(f)
			res := f.run(contract.PrepArgs{})
			if n := f.count("swapoff -a"); n != tc.wantOff {
				t.Fatalf("swapoff -a should be called %d times, got %d", tc.wantOff, n)
			}
			if tc.wantNote != "" {
				prepAssertHas(t, "Skipped", res.Skipped, tc.wantNote)
			}
			if f.env.FileExists(prepFstabPath) {
				t.Fatalf("fstab must not be created when it does not exist")
			}
		})
	}
}

// TestPrepContainerdConfigChangedBacksUpAndRestarts 钉住"不一致 → 备份 + 写 + 按需重启"。
func TestPrepContainerdConfigChangedBacksUpAndRestarts(t *testing.T) {
	f := newPrepFixture(t)
	const current = "version = 2\n"
	const desired = "version = 3\nroot = \"/var/lib/containerd\"\n"
	f.write(prepContainerdConfigPath, current)

	res := f.run(contract.PrepArgs{Runtime: &contract.RuntimeConfig{ConfigTOML: []byte(desired)}})

	if got := f.content(prepContainerdConfigPath); got != desired {
		t.Fatalf("new config content wrong: %q", got)
	}
	backups := f.backups()
	if len(backups) != 1 || !strings.HasPrefix(backups[0], "config.toml.bak-") {
		t.Fatalf("expected 1 config.toml.bak-<unix seconds> backup, got %q", backups)
	}
	if got := f.content("/etc/containerd/" + backups[0]); got != current {
		t.Fatalf("backup should contain the old content, got %q", got)
	}
	if n := f.count("systemctl restart containerd"); n != 1 {
		t.Fatalf("config.toml changed; containerd should restart once, got %d", n)
	}
	if !res.ContainerdRestarted {
		t.Fatal("config.toml changed; ContainerdRestarted should be true")
	}
	foundApplied := false
	for _, entry := range res.Applied {
		if strings.HasPrefix(entry, "/etc/containerd/config.toml (wrote new config, old file backed up as /etc/containerd/config.toml.bak-") {
			foundApplied = true
		}
	}
	if !foundApplied {
		t.Fatalf("Applied should contain a config.toml entry with the backup path, got %q", res.Applied)
	}
}

// TestPrepCertsDPerPrefix 钉住 certs.d 逐前缀比对：一致进 Skipped、不同进 Applied，且不触发重启。
func TestPrepCertsDPerPrefix(t *testing.T) {
	f := newPrepFixture(t)
	const desired = "version = 3\n"
	f.write(prepContainerdConfigPath, desired)
	f.write("/etc/containerd/certs.d/docker.io/hosts.toml", "server = \"https://mirror.example.com\"\n")

	rt := contract.RuntimeConfig{
		ConfigTOML: []byte(desired),
		CertsD: map[string][]byte{
			"docker.io":       []byte("server = \"https://mirror.example.com\"\n"),
			"registry.k8s.io": []byte("server = \"https://registry.k8s.io\"\n"),
		},
	}
	res := f.run(contract.PrepArgs{Runtime: &rt})

	if got := f.content("/etc/containerd/certs.d/registry.k8s.io/hosts.toml"); got != "server = \"https://registry.k8s.io\"\n" {
		t.Fatalf("new prefix content wrong: %q", got)
	}
	if got := f.content("/etc/containerd/certs.d/docker.io/hosts.toml"); got != "server = \"https://mirror.example.com\"\n" {
		t.Fatalf("an identical prefix must not be rewritten: %q", got)
	}
	prepAssertHas(t, "Applied", res.Applied, "/etc/containerd/certs.d/registry.k8s.io/hosts.toml (written (certs.d does not need a containerd restart))")
	prepAssertHas(t, "Skipped", res.Skipped, "/etc/containerd/certs.d/docker.io/hosts.toml (content identical, not changed)")
	prepAssertHas(t, "Skipped", res.Skipped, "/etc/containerd/config.toml (content identical, not changed)")
	prepAssertNotHas(t, "Applied", res.Applied, "/etc/containerd/certs.d/docker.io/hosts.toml (written (certs.d does not need a containerd restart))")

	// certs.d 改了不重启：containerd 每次拉镜像时按前缀现查这个目录。
	if n := f.count("systemctl restart containerd"); n != 0 {
		t.Fatalf("containerd must not restart when only certs.d changed, got %d", n)
	}
	if res.ContainerdRestarted {
		t.Fatal("ContainerdRestarted must be false when only certs.d changed")
	}
}

// TestPrepRejectsUnsafeRuntimeInput 钉住两个"拒绝写"的护栏：空配置与越界前缀。
func TestPrepRejectsUnsafeRuntimeInput(t *testing.T) {
	t.Run("empty config.toml: refuse to overwrite", func(t *testing.T) {
		f := newPrepFixture(t)
		_, err := Prep(context.Background(), f.deps(), contract.PrepArgs{
			Runtime: &contract.RuntimeConfig{ConfigTOML: []byte("  \n")},
		})
		if err == nil || !strings.Contains(err.Error(), "is empty") {
			t.Fatalf("empty config must error and state the reason, got: %v", err)
		}
		if f.env.FileExists(prepContainerdConfigPath) {
			t.Fatal("config.toml must not be left behind after the refusal")
		}
		if n := f.count("systemctl restart containerd"); n != 0 {
			t.Fatalf("containerd must not restart after the refusal, got %d", n)
		}
	})

	// 前缀直接变成 certs.d 下的目录名：允许嵌套（containerd 2.x 的仓库路径前缀），
	// 但任何能走出去的写法都必须被拦住。
	for _, prefix := range []string{"../../etc/cron.d", "/etc/cron.d", "..", "", "a/../../b"} {
		t.Run("reject prefix "+strings.ReplaceAll(prefix, "/", "_"), func(t *testing.T) {
			f := newPrepFixture(t)
			_, err := Prep(context.Background(), f.deps(), contract.PrepArgs{
				Runtime: &contract.RuntimeConfig{
					ConfigTOML: []byte("version = 3\n"),
					CertsD:     map[string][]byte{prefix: []byte("x\n")},
				},
			})
			if err == nil || !strings.Contains(err.Error(), "invalid certs.d prefix") {
				t.Fatalf("out-of-bounds prefix %q must error, got: %v", prefix, err)
			}
			if got := f.env.Glob("/etc/containerd/certs.d/*/hosts.toml"); len(got) != 0 {
				t.Fatalf("out-of-bounds prefix must not write any hosts.toml, got %q", got)
			}
		})
	}

	t.Run("nested registry path prefix is allowed to be written", func(t *testing.T) {
		f := newPrepFixture(t)
		f.run(contract.PrepArgs{Runtime: &contract.RuntimeConfig{
			ConfigTOML: []byte("version = 3\n"),
			CertsD:     map[string][]byte{"registry.example.com/proj": []byte("server = \"https://mirror.example.com\"\n")},
		}})
		if got := f.content("/etc/containerd/certs.d/registry.example.com/proj/hosts.toml"); got != "server = \"https://mirror.example.com\"\n" {
			t.Fatalf("nested prefix hosts.toml content wrong: %q", got)
		}
	})
}

// TestPrepFailuresNameTheStep 钉住"失败要说清哪一项没做到"：错误里必须能直接看到那一步。
func TestPrepFailuresNameTheStep(t *testing.T) {
	cases := []struct {
		name     string
		breakIt  func(f *prepFixture)
		args     contract.PrepArgs
		wantSubs []string
	}{
		{
			name:     "module load failure names the module",
			breakIt:  func(f *prepFixture) { delete(f.cmds, "modprobe nf_conntrack") },
			wantSubs: []string{"nf_conntrack"},
		},
		{
			name:     "sysctl not in effect names the command and file",
			breakIt:  func(f *prepFixture) { delete(f.cmds, "sysctl --system") },
			wantSubs: []string{"sysctl --system", prepSysctlPath},
		},
		{
			name:     "containerd restart failure names the command",
			breakIt:  func(f *prepFixture) { delete(f.cmds, "systemctl restart containerd") },
			args:     contract.PrepArgs{Runtime: &contract.RuntimeConfig{ConfigTOML: []byte("version = 3\n")}},
			wantSubs: []string{"systemctl restart containerd"},
		},
		{
			name:     "empty runtime config states the refusal reason",
			breakIt:  func(f *prepFixture) {},
			args:     contract.PrepArgs{Runtime: &contract.RuntimeConfig{ConfigTOML: []byte(" ")}},
			wantSubs: []string{"is empty"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrepFixture(t)
			tc.breakIt(f)
			_, err := Prep(context.Background(), f.deps(), tc.args)
			if err == nil {
				t.Fatal("prep must return an error when this step fails")
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(err.Error(), sub) {
					t.Fatalf("error should contain %q, got: %v", sub, err)
				}
			}
		})
	}
}

// TestPrepHostsHandling 钉住 /etc/hosts 的三种形态：可解析不动、不可解析补一行、且只补一次。
func TestPrepHostsHandling(t *testing.T) {
	t.Run("resolvable: not a single byte changes", func(t *testing.T) {
		f := newPrepFixture(t)
		const hosts = "127.0.0.1 localhost\n"
		f.write(prepHostsPath, hosts)
		res := f.run(contract.PrepArgs{})
		if got := f.content(prepHostsPath); got != hosts {
			t.Fatalf("%s must not be changed: %q", prepHostsPath, got)
		}
		prepAssertHas(t, "Skipped", res.Skipped, "/etc/hosts (hostname gpu-1 already resolves)")
	})

	t.Run("unresolvable: add one line without duplicating", func(t *testing.T) {
		f := newPrepFixture(t)
		delete(f.cmds, "getent hosts gpu-1") // not registered = command missing = cannot resolve
		f.write(prepHostsPath, "127.0.0.1 localhost\n")
		res := f.run(contract.PrepArgs{})
		const want = "127.0.0.1 localhost\n127.0.1.1 gpu-1\n"
		if got := f.content(prepHostsPath); got != want {
			t.Fatalf("%s content wrong\ngot: %q\nwant: %q", prepHostsPath, got, want)
		}
		prepAssertHas(t, "Applied", res.Applied, "/etc/hosts (appended 127.0.1.1 gpu-1)")

		// 第二遍：getent 仍然不可用（非 glibc 的机器就是这种形态），靠"行已存在"保证幂等。
		second := f.run(contract.PrepArgs{})
		if got := f.content(prepHostsPath); got != want {
			t.Fatalf("%s changed after rerun\ngot: %q\nwant: %q", prepHostsPath, got, want)
		}
		prepAssertHas(t, "second run Skipped", second.Skipped, "/etc/hosts (127.0.1.1 gpu-1 already exists)")
	})

	t.Run("original file without trailing newline does not join lines", func(t *testing.T) {
		f := newPrepFixture(t)
		delete(f.cmds, "getent hosts gpu-1")
		f.write(prepHostsPath, "127.0.0.1 localhost")
		f.run(contract.PrepArgs{})
		const want = "127.0.0.1 localhost\n127.0.1.1 gpu-1\n"
		if got := f.content(prepHostsPath); got != want {
			t.Fatalf("%s content wrong\ngot: %q\nwant: %q", prepHostsPath, got, want)
		}
	})
}

// TestPrepMergeContainerdConfig 钉住 nvidia 合并这个纯函数，含它的局限（行导向、不解析 TOML）。
func TestPrepMergeContainerdConfig(t *testing.T) {
	const (
		desiredPlain = "version = 2\n" +
			"[plugins.\"io.containerd.grpc.v1.cri\".containerd]\n" +
			"  snapshotter = \"overlayfs\"\n"
		currentGPU = "version = 2\n" +
			"imports = [\"/etc/containerd/conf.d/*.toml\"]\n" +
			"[plugins.\"io.containerd.grpc.v1.cri\".containerd]\n" +
			"  snapshotter = \"overlayfs\"\n" +
			"[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.nvidia]\n" +
			"  runtime_type = \"io.containerd.runc.v2\"\n" +
			"[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.nvidia.options]\n" +
			"  BinaryName = \"/usr/bin/nvidia-container-runtime\"\n"
		// 合并结果：desired 原样 + 补回的 imports（顶层，必须在第一张表之前）+ 两段 nvidia 子树。
		wantMergedGPU = "version = 2\n" +
			"imports = [\"/etc/containerd/conf.d/*.toml\"]\n" +
			"[plugins.\"io.containerd.grpc.v1.cri\".containerd]\n" +
			"  snapshotter = \"overlayfs\"\n" +
			"\n" +
			"[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.nvidia]\n" +
			"  runtime_type = \"io.containerd.runc.v2\"\n" +
			"\n" +
			"[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.nvidia.options]\n" +
			"  BinaryName = \"/usr/bin/nvidia-container-runtime\"\n"
		// desired 自己就有 nvidia 段与 conf.d imports：一条都不许重复搬。
		desiredWithGPU = "version = 2\n" +
			"imports = [\"/etc/containerd/conf.d/*.toml\"]\n" +
			"[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.nvidia]\n" +
			"  runtime_type = \"io.containerd.runc.v2\"\n"
		// desired 自带完整的 nvidia 注入（含 .options 子表，与 current 等价）：一条都不许重复搬。
		desiredFullGPU = desiredWithGPU +
			"[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.nvidia.options]\n" +
			"  BinaryName = \"/usr/bin/nvidia-container-runtime\"\n"
	)

	cases := []struct {
		name         string
		desired      string
		current      string
		want         string
		wantInjected bool
	}{
		{
			name:         "current has nvidia section and conf.d imports, desired has none → move them over",
			desired:      desiredPlain,
			current:      currentGPU,
			want:         wantMergedGPU,
			wantInjected: true,
		},
		{
			name:         "both sides have equivalent sections → no duplicates",
			desired:      desiredFullGPU,
			current:      currentGPU,
			want:         desiredFullGPU,
			wantInjected: false,
		},
		{
			// 段级去重（按规范表路径）而不是"desired 里有任意 nvidia 表就整体不搬"：
			// desired 缺 .options 子表时把它补上，已有的主表那份不重复追加。
			name:    "desired has only the nvidia main table, missing .options subtable → add only the subtable",
			desired: desiredWithGPU,
			current: currentGPU,
			want: desiredWithGPU +
				"\n[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.nvidia.options]\n" +
				"  BinaryName = \"/usr/bin/nvidia-container-runtime\"\n",
			wantInjected: true,
		},
		{
			name:         "current has no nvidia → desired unchanged",
			desired:      desiredPlain,
			current:      "version = 2\n[plugins]\n  foo = 1\n",
			want:         desiredPlain,
			wantInjected: false,
		},
		{
			name:         "nvidia subtable with different case is still recognized (same gate check)",
			desired:      "version = 2\n",
			current:      "[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.NVIDIA]\n  runtime_type = \"x\"\n",
			want:         "version = 2\n\n[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.NVIDIA]\n  runtime_type = \"x\"\n",
			wantInjected: true,
		},
		{
			name:         "top-level conf.d imports are inserted before the first table",
			desired:      "version = 2\n[plugins]\n  key = 1\n",
			current:      "imports = [\"/etc/containerd/conf.d/*.toml\"]\nversion = 2\n",
			want:         "version = 2\nimports = [\"/etc/containerd/conf.d/*.toml\"]\n[plugins]\n  key = 1\n",
			wantInjected: true,
		},
		{
			name:         "desired already has conf.d imports → unchanged",
			desired:      "imports = [\"/etc/containerd/conf.d/other.toml\"]\nversion = 2\n",
			current:      "imports = [\"/etc/containerd/conf.d/*.toml\"]\n",
			want:         "imports = [\"/etc/containerd/conf.d/other.toml\"]\nversion = 2\n",
			wantInjected: false,
		},
		{
			name:         "current imports reference elsewhere → not an ignorable difference, not moved",
			desired:      "version = 2\n",
			current:      "imports = [\"/root/mirror.toml\"]\n",
			want:         "version = 2\n",
			wantInjected: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, injected := prepMergeContainerdConfig([]byte(tc.desired), []byte(tc.current))
			if string(got) != tc.want {
				t.Fatalf("merge result wrong\ngot:\n%s\nwant:\n%s", got, tc.want)
			}
			if injected != tc.wantInjected {
				t.Fatalf("injected = %v, want %v", injected, tc.wantInjected)
			}
		})
	}
}

// TestPrepMarkerPredicates 把与 internal/move 一致的那三个判据的形态钉在测试里：
// 它们一旦漂移，就会出现"门禁说差异可忽略、prep 却把它删了"。
func TestPrepMarkerPredicates(t *testing.T) {
	paths := []struct{ line, want string }{
		{`[plugins."io.containerd.cri.v1.runtime".containerd]`, "plugins.io.containerd.cri.v1.runtime.containerd"},
		{`[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.nvidia]`, "plugins.io.containerd.grpc.v1.cri.containerd.runtimes.nvidia"},
		{"[a.b]", "a.b"},
	}
	for _, tc := range paths {
		if got := prepCanonicalTablePath(tc.line); got != tc.want {
			t.Fatalf("prepCanonicalTablePath(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}

	imports := []struct {
		line string
		want bool
	}{
		{`imports = ["/etc/containerd/conf.d/*.toml"]`, true},
		{`imports = ["/etc/containerd/conf.d/a.toml", '/etc/containerd/conf.d/b.toml']`, true},
		{`imports = ["/root/mirror.toml"]`, false},
		{`imports = ["/etc/containerd/conf.d/a.toml", "/root/mirror.toml"]`, false},
		{`imports = []`, false},
		{`importer = ["/etc/containerd/conf.d/*.toml"]`, false},
	}
	for _, tc := range imports {
		if got := prepIsConfDOnlyImports(tc.line); got != tc.want {
			t.Fatalf("prepIsConfDOnlyImports(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

// TestPrepKeepsNvidiaInjectionEndToEnd 是本动作最重要的一条真实形态：目标控制面下发的配置不含
// nvidia 段，节点上有；写完之后节点上仍必须有那段，而且第二遍 prep 必须完全不动（否则每搬一次
// 就重启一次 containerd，并把备份目录塞满）。
func TestPrepKeepsNvidiaInjectionEndToEnd(t *testing.T) {
	f := newPrepFixture(t)
	const desired = "version = 2\n" +
		"[plugins.\"io.containerd.grpc.v1.cri\".containerd]\n" +
		"  snapshotter = \"overlayfs\"\n"
	const currentGPU = "version = 2\n" +
		"imports = [\"/etc/containerd/conf.d/*.toml\"]\n" +
		"[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.nvidia]\n" +
		"  runtime_type = \"io.containerd.runc.v2\"\n" +
		"[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.nvidia.options]\n" +
		"  BinaryName = \"/usr/bin/nvidia-container-runtime\"\n"
	f.write(prepContainerdConfigPath, currentGPU)
	rt := contract.RuntimeConfig{ConfigTOML: []byte(desired)}

	first := f.run(contract.PrepArgs{Runtime: &rt})
	written := f.content(prepContainerdConfigPath)
	for _, must := range []string{
		"runtimes.nvidia]",
		"runtimes.nvidia.options]",
		"BinaryName = \"/usr/bin/nvidia-container-runtime\"",
		"imports = [\"/etc/containerd/conf.d/*.toml\"]",
	} {
		if !strings.Contains(written, must) {
			t.Fatalf("written config lost the nvidia injection, missing %q\ngot:\n%s", must, written)
		}
	}
	if !first.ContainerdRestarted {
		t.Fatal("first run did change config.toml; ContainerdRestarted should be true")
	}
	foundNote := false
	for _, entry := range first.Applied {
		if strings.Contains(entry, "kept the nvidia injection already on the node") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("Applied should say the nvidia injection was preserved, got %q", first.Applied)
	}

	second := f.run(contract.PrepArgs{Runtime: &rt})
	if second.ContainerdRestarted {
		t.Fatal("second run content is identical; containerd must not restart")
	}
	if got := f.content(prepContainerdConfigPath); got != written {
		t.Fatalf("second run changed the file\ngot:\n%s\nwant:\n%s", got, written)
	}
	prepAssertHas(t, "second run Skipped", second.Skipped, "/etc/containerd/config.toml (content identical, not changed)")
	if n := f.count("systemctl restart containerd"); n != 1 {
		t.Fatalf("two prep runs should restart containerd only once in total, got %d", n)
	}
	if backups := f.backups(); len(backups) != 1 {
		t.Fatalf("two prep runs should leave only 1 backup, got %q", backups)
	}
}
