package move

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// 目标控制面（没有 GPU，也就不带 nvidia 注入）的 containerd 配置。
const cpContainerdConf = `version = 2
root = "/var/lib/containerd"
[plugins]
  [plugins.'io.containerd.cri.v1.runtime']
    sandbox_image = "registry.example.com/pause:3.10"
    [plugins.'io.containerd.cri.v1.runtime'.containerd]
      default_runtime_name = "runc"
      [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
        runtime_type = "io.containerd.runc.v2"
`

// GPU 节点：GPU Operator 额外注入了 conf.d imports 与 nvidia 运行时。
const gpuNodeContainerdConf = `version = 2
imports = ["/etc/containerd/conf.d/*.toml"]
root = "/var/lib/containerd"
[plugins]
  [plugins.'io.containerd.cri.v1.runtime']
    sandbox_image = "registry.example.com/pause:3.10"
    [plugins.'io.containerd.cri.v1.runtime'.containerd]
      default_runtime_name = "runc"
      [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
        runtime_type = "io.containerd.runc.v2"
      [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.nvidia]
        runtime_type = "io.containerd.runc.v2"
        [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.nvidia.options]
          BinaryName = "/usr/bin/nvidia-container-runtime"
`

// TestClassifyContainerdDrift：只有"确定性注入"才忽略，其余差异照旧算真差异。
//
// 这条门禁的参照物是目标控制面，而 GPU 节点上必然多出 GPU Operator 写的 nvidia 运行时与
// conf.d imports——两套集群完全同构也会命中。默认忽略它，是为了不把一个确定性误报变成
// "每次都闭眼加 --allow-runtime-drift" 的例行操作。
func TestClassifyContainerdDrift(t *testing.T) {
	cases := []struct {
		name        string
		node, cp    string
		wantBenign  bool
		wantIgnored string // benign 时，摘要里应当出现的关键词
		wantDetail  string // 非 benign 时，说明里应当出现的关键词
	}{
		{
			name: "只有 GPU Operator 的注入", node: gpuNodeContainerdConf, cp: cpContainerdConf,
			wantBenign: true, wantIgnored: "nvidia",
		},
		{
			// 真机上最可能的形态：nvidia 运行时实际写在 conf.d/99-nvidia.toml 里（不参与比对），
			// 于是 config.toml 的差异就只剩那一行 imports（见 docs/research/…§5.4）。
			name: "只多了一行 conf.d imports",
			node: strings.Replace(cpContainerdConf, "version = 2\n",
				"version = 2\nimports = [\"/etc/containerd/conf.d/*.toml\"]\n", 1),
			cp:         cpContainerdConf,
			wantBenign: true, wantIgnored: "imports",
		},
		{
			name:       "只有注释与缩进差异",
			node:       cpContainerdConf,
			cp:         "# 目标控制面\n" + strings.ReplaceAll(cpContainerdConf, "  [plugins", "[plugins"),
			wantBenign: true, wantIgnored: "注释",
		},
		{
			name:       "sandbox 镜像都不一样了（真差异）",
			node:       strings.Replace(gpuNodeContainerdConf, "pause:3.10", "pause:3.9", 1),
			cp:         cpContainerdConf,
			wantDetail: "sandbox_image",
		},
		{
			name: "imports 指向 conf.d 之外（真差异）",
			node: strings.Replace(gpuNodeContainerdConf,
				`imports = ["/etc/containerd/conf.d/*.toml"]`,
				`imports = ["/etc/containerd/conf.d/*.toml", "/root/mirror.toml"]`, 1),
			cp:         cpContainerdConf,
			wantDetail: "imports",
		},
		{
			name: "nvidia 之外还多了别的运行时（真差异）",
			node: gpuNodeContainerdConf +
				"      [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kata]\n        runtime_type = \"io.containerd.kata.v2\"\n",
			cp:         cpContainerdConf,
			wantDetail: "runtimes.kata",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			benign, ignored, detail := classifyContainerdDrift(c.node, c.cp)
			if benign != c.wantBenign {
				t.Fatalf("benign = %v，期望 %v（ignored=%q detail=%q）", benign, c.wantBenign, ignored, detail)
			}
			if c.wantBenign {
				if detail != "" {
					t.Errorf("可忽略时不该再有待确认差异，得到 %q", detail)
				}
				if c.wantIgnored != "" && !strings.Contains(ignored, c.wantIgnored) {
					t.Errorf("忽略摘要应说明忽略了什么（含 %q），得到 %q", c.wantIgnored, ignored)
				}
				return
			}
			if !strings.Contains(detail, c.wantDetail) {
				t.Errorf("差异说明应点到具体内容（含 %q），得到 %q", c.wantDetail, detail)
			}
			// 非 benign 时若同时摘过注入，ignored 仍会带回来（调用方把它拼进差异说明，
			// 见 checkRuntimeDrift）：那正是混合情形，不该被当成"全部可忽略"。
		})
	}
}

// TestNormalizeContainerdConfigKeepsEverythingElse：归一化只摘注入，不能顺手吞掉真差异。
func TestNormalizeContainerdConfigKeepsEverythingElse(t *testing.T) {
	norm, notes := normalizeContainerdConfig(gpuNodeContainerdConf)
	for _, want := range []string{"pause:3.10", "runtime_type", "default_runtime_name"} {
		if !strings.Contains(norm, want) {
			t.Errorf("归一化后应保留 %q：\n%s", want, norm)
		}
	}
	if strings.Contains(norm, "nvidia") || strings.Contains(norm, "conf.d") {
		t.Errorf("注入内容应被摘掉：\n%s", norm)
	}
	if len(notes) != 2 {
		t.Errorf("应分别说明两类注入，得到 %q", notes)
	}
}

// TestIsConfDOnlyImports：路径白名单只认 /etc/containerd/conf.d/。
func TestIsConfDOnlyImports(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{`imports = ["/etc/containerd/conf.d/*.toml"]`, true},
		{`imports = ["/etc/containerd/conf.d/a.toml", "/etc/containerd/conf.d/b.toml"]`, true},
		{`imports = ["/root/mirror.toml"]`, false},
		{`imports = ["/etc/containerd/conf.d/a.toml", "/root/mirror.toml"]`, false},
		{`imports = []`, false},
		{`imports =`, false},
		{`importsX = ["/etc/containerd/conf.d/a.toml"]`, false},
		{`# imports = ["/etc/containerd/conf.d/a.toml"]`, false},
	}
	for _, c := range cases {
		if got := isConfDOnlyImports(c.line); got != c.want {
			t.Errorf("isConfDOnlyImports(%q) = %v，期望 %v", c.line, got, c.want)
		}
	}
}

// TestDiffLinesSummarizes：真差异必须能一眼看出差在哪（而不是只给两个 sha256 前缀）。
// 注意 diffLines 拿到的已经是归一化（带表路径、已排序）的文本。
func TestDiffLinesSummarizes(t *testing.T) {
	got := diffLines("a :: x = 1", "a :: x = 2", 5)
	if !strings.Contains(got, "x = 1") || !strings.Contains(got, "x = 2") {
		t.Errorf("差异行摘要应分别列出两侧内容，得到 %q", got)
	}
}

// TestClassifyIgnoresFormatOnly：键序/表序/缩进/引号写法这些形式差异一律不算差异。
//
// 真机上 GPU Operator 会用 containerd config dump 风格重写 config.toml（键按字母序、
// 子表挤到父表标量之后），所以“重排”是常态而不是异常。
func TestClassifyIgnoresFormatOnly(t *testing.T) {
	// 同一份内容，一边紧凑、一边重排 + 换引号写法 + 加缩进。
	a := "version = 4\n[plugins.\"io.containerd.cri.v1.runtime\"]\nsandbox_image = \"x\"\ndisable_apparmor = false\n"
	b := "version = 4\n[plugins.'io.containerd.cri.v1.runtime']\n\tdisable_apparmor = false\n\tsandbox_image = \"x\"\n"
	benign, ignored, detail := classifyContainerdDrift(a, b)
	if !benign {
		t.Fatalf("只有形式差异时应判为可忽略；得到 detail=%q", detail)
	}
	if !strings.Contains(ignored, "形式差异") {
		t.Errorf("应说明只是形式差异，得到 %q", ignored)
	}

	// 反证：键被挪进另一张表，必须重新拦下来（这正是“排序”与“挂表路径”的差别）。
	moved := strings.Replace(b, "[plugins.'io.containerd.cri.v1.runtime']", "[plugins.other]", 1)
	if benign, _, detail := classifyContainerdDrift(a, moved); benign || !strings.Contains(detail, "sandbox_image") {
		t.Errorf("键被挪进别的表应算真差异，得到 benign=%v detail=%q", benign, detail)
	}
}

// TestClassifyMixedDriftKeepsBothFacts：注入与真差异同时存在时，两件事都要留住——
// 工具报的是"仍有真差异"，但也要能说清"nvidia 那段我已经按预期忽略了"。
func TestClassifyMixedDriftKeepsBothFacts(t *testing.T) {
	node := strings.Replace(gpuNodeContainerdConf, "pause:3.10", "pause:3.9", 1)
	benign, ignored, detail := classifyContainerdDrift(node, cpContainerdConf)
	if benign {
		t.Fatal("sandbox 镜像不同是真差异，不该被判为可忽略")
	}
	if !strings.Contains(ignored, "nvidia") || !strings.Contains(ignored, "imports") {
		t.Errorf("应说明已摘掉哪些注入，得到 %q", ignored)
	}
	if !strings.Contains(detail, "sandbox_image") {
		t.Errorf("应点到真差异，得到 %q", detail)
	}
}

// replaySSH 造一个"照本宣科"的假 ssh：按 (主机, 远端命令) 回放预设内容。
//
// 这条门禁要真读两台机器的文件，纯函数测试只能覆盖判定的一半——fileText 的标记解析、
// 两台主机的取样、以及"谁和谁比"都在 SSH 那一侧。这里用假 ssh 把整条链路跑通。
//
// sshx 的 argv 形态是 [...opts, "--", host, cmd]：倒数第二个是主机，最后一个是远端命令。
// 内容经环境变量传入，省掉转义地狱；sha256 由 /bin/sh 现算，避免测试依赖宿主机工具。
func replaySSH(t *testing.T) *sshx.Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ssh")
	const script = `#!/bin/sh
last=""; second=""
for a in "$@"; do second="$last"; last="$a"; done
case "$last" in
  *runc*) v="$FAKE_RUNC" ;;
  *config.toml*)
    case "$second" in
      node1) v="$FAKE_NODE_CONF" ;;
      cp1)   v="$FAKE_CP_CONF" ;;
      *) echo "unknown host: $second" >&2; exit 9 ;;
    esac ;;
  *) echo "unexpected command: $last" >&2; exit 9 ;;
esac
if [ -z "$v" ]; then
  case "$last" in
    *sha256sum*) echo MISSING; exit 0 ;;
    *) echo "(empty)" ;;
  esac
  exit 0
fi
case "$last" in
  *sha256sum*) printf '%s' "$v" | sha256sum | cut -d' ' -f1 ;;
  *EXISTS*)    printf 'EXISTS\n%s' "$v" ;;
  *) echo "unexpected command: $last" >&2; exit 9 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := sshx.New(sshx.Config{SSHPath: path, ConnectTimeout: fakeSSHTimeout, CommandTimeout: fakeSSHTimeout})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func driftSession(t *testing.T) *Session {
	t.Helper()
	return &Session{
		SSH:    replaySSH(t),
		Log:    testLogger(),
		NodeIP: "node1",
		To:     registry.Cluster{Name: "mlops", APIServer: "cp1"},
	}
}

// TestCheckRuntimeDriftIgnoresGPUInjection：GPU 节点带着 GPU Operator 的注入去核对时，
// 不该再拦、也不该再要求手动加旗标——但必须说清忽略了什么。
func TestCheckRuntimeDriftIgnoresGPUInjection(t *testing.T) {
	t.Setenv("FAKE_NODE_CONF", gpuNodeContainerdConf)
	t.Setenv("FAKE_CP_CONF", cpContainerdConf)
	t.Setenv("FAKE_RUNC", "runc-binary-same-on-both")

	drift, benign, skipped := checkRuntimeDrift(context.Background(), driftSession(t))
	if drift != nil {
		t.Fatalf("GPU Operator 的确定性注入不该拦：%v", drift)
	}
	if len(benign) != 1 {
		t.Fatalf("应报出 1 条按预期忽略的差异，得到 %v", benign)
	}
	if !strings.Contains(benign[0], containerdConfigPath) ||
		!strings.Contains(benign[0], "nvidia") || !strings.Contains(benign[0], "imports") {
		t.Errorf("忽略说明要写明文件与忽略了什么，得到 %q", benign[0])
	}
	if len(skipped) != 0 {
		t.Errorf("两份文件都在，不该报 skipped：%v", skipped)
	}
}

// TestCheckRuntimeDriftStillGatesRealDiff：真差异照旧拒绝，且说明要给出差异行。
func TestCheckRuntimeDriftStillGatesRealDiff(t *testing.T) {
	t.Setenv("FAKE_NODE_CONF", strings.Replace(gpuNodeContainerdConf, "pause:3.10", "pause:3.9", 1))
	t.Setenv("FAKE_CP_CONF", cpContainerdConf)
	t.Setenv("FAKE_RUNC", "runc-binary-same-on-both")

	drift, benign, _ := checkRuntimeDrift(context.Background(), driftSession(t))
	if drift == nil {
		t.Fatal("sandbox 镜像不同是真差异，必须拦住")
	}
	if !strings.Contains(drift.Error(), "sandbox_image") {
		t.Errorf("差异说明应点到 sandbox_image，得到 %q", drift.Error())
	}
	// 混合情形：门禁照样拦，但差异说明里要把"nvidia 那段已按预期忽略"一并讲清（不另报 benign，
	// 免得预检在拒绝的同时又输出一条"按预期忽略"让人以为没事）。
	if !strings.Contains(drift.Error(), "另已按预期忽略") {
		t.Errorf("混合情形要说明已忽略的注入：err=%q", drift.Error())
	}
	if len(benign) != 0 {
		t.Errorf("门禁已拒绝时不该再报「按预期忽略」：%v", benign)
	}
}

// TestCheckRuntimeDriftBothMissingIsSkipped：两侧都没有的文件算"未参与核对"，不算通过。
func TestCheckRuntimeDriftBothMissingIsSkipped(t *testing.T) {
	t.Setenv("FAKE_NODE_CONF", "")
	t.Setenv("FAKE_CP_CONF", "")
	t.Setenv("FAKE_RUNC", "")

	drift, benign, skipped := checkRuntimeDrift(context.Background(), driftSession(t))
	if drift != nil {
		t.Fatalf("两侧都缺失不该报差异：%v", drift)
	}
	if len(benign) != 0 {
		t.Errorf("都不存在就无从忽略，benign 应为空：%v", benign)
	}
	if len(skipped) != 2 {
		t.Fatalf("两个文件都应记为 skipped，得到 %v", skipped)
	}
}

// 以下两份是**真机抓下来的**一对文件（2026-11-10，sd1 环境）：
// 左边是 mlops 控制面（手写的 kubespray 风格），右边是要搬的 GPU 节点
// （被 GPU Operator 用 containerd config dump 风格重写过：键按字母序、子表挪到父表标量之后）。
// 逐项核对过：两者除那一行 imports 外，键值完全相同。
const (
	realCPContainerdConf = `version = 4

root = "/var/lib/containerd"
state = "/run/containerd"
oom_score = 0


[grpc]
  max_recv_message_size = 16777216
  max_send_message_size = 16777216

[debug]
  address = ""
  level = "info"
  format = ""
  uid = 0
  gid = 0

[metrics]
  address = ""
  grpc_histogram = false

[plugins]
  [plugins."io.containerd.cri.v1.runtime"]
    max_container_log_line_size = 16384
    enable_unprivileged_ports = false
    enable_unprivileged_icmp = false
    enable_selinux = false
    disable_apparmor = false
    tolerate_missing_hugetlb_controller = true
    disable_hugetlb_controller = true

   [plugins."io.containerd.cri.v1.runtime".containerd]
     default_runtime_name = "runc"
     [plugins."io.containerd.cri.v1.runtime".containerd.runtimes]
       [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc]
         runtime_type = "io.containerd.runc.v2"
         base_runtime_spec = "/etc/containerd/cri-base.json"

         [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc.options]
           Root = ""
           SystemdCgroup = true
           BinaryName = "/usr/local/bin/runc"

  [plugins."io.containerd.cri.v1.images"]
    snapshotter = "overlayfs"
    image_pull_progress_timeout = "5m"
  [plugins."io.containerd.cri.v1.images".pinned_images]
    sandbox = "mir.blsc.cn/k8s.gcr.io/pause:3.10.2"
  [plugins."io.containerd.cri.v1.images".registry]
    config_path = "/etc/containerd/certs.d"

  [plugins."io.containerd.nri.v1.nri"]
    disable = false
`

	realGPUNodeContainerdConf = `imports = ["/etc/containerd/conf.d/*.toml"]
oom_score = 0
root = "/var/lib/containerd"
state = "/run/containerd"
version = 4

[debug]
  address = ""
  format = ""
  gid = 0
  level = "info"
  uid = 0

[grpc]
  max_recv_message_size = 16777216
  max_send_message_size = 16777216

[metrics]
  address = ""
  grpc_histogram = false

[plugins]

  [plugins."io.containerd.cri.v1.images"]
    image_pull_progress_timeout = "5m"
    snapshotter = "overlayfs"

    [plugins."io.containerd.cri.v1.images".pinned_images]
      sandbox = "mir.blsc.cn/k8s.gcr.io/pause:3.10.2"

    [plugins."io.containerd.cri.v1.images".registry]
      config_path = "/etc/containerd/certs.d"

  [plugins."io.containerd.cri.v1.runtime"]
    disable_apparmor = false
    disable_hugetlb_controller = true
    enable_selinux = false
    enable_unprivileged_icmp = false
    enable_unprivileged_ports = false
    max_container_log_line_size = 16384
    tolerate_missing_hugetlb_controller = true

    [plugins."io.containerd.cri.v1.runtime".containerd]
      default_runtime_name = "runc"

      [plugins."io.containerd.cri.v1.runtime".containerd.runtimes]

        [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc]
          base_runtime_spec = "/etc/containerd/cri-base.json"
          runtime_type = "io.containerd.runc.v2"

          [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc.options]
            BinaryName = "/usr/local/bin/runc"
            Root = ""
            SystemdCgroup = true

  [plugins."io.containerd.nri.v1.nri"]
    disable = false
`
)

// TestClassifyRealGPUNodePair：真机抓下来的一对文件必须判为"可忽略"。
//
// 这一对的特征是：字节差异很大（整份文件被 config dump 重排 + 多一行 imports），
// 语义差异只有那一行 imports。用户那边搬 GPU 节点每次都会命中，所以这是回归基线：
// 一旦归一化退化成"只认缩进/注释"，这条用例会立刻红。
func TestClassifyRealGPUNodePair(t *testing.T) {
	benign, ignored, detail := classifyContainerdDrift(realGPUNodeContainerdConf, realCPContainerdConf)
	if !benign {
		t.Fatalf("真机这一对只差一行 imports，应判为可忽略；得到 detail=%q", detail)
	}
	if !strings.Contains(ignored, "imports") {
		t.Errorf("忽略摘要应点出 imports 那一行，得到 %q", ignored)
	}
	// 反证：把两侧任意一个真实语义值改掉，必须重新拦下来（否则就是归一化过头了）。
	for _, changed := range []string{
		strings.Replace(realGPUNodeContainerdConf, `root = "/var/lib/containerd"`, `root = "/var/lib/other"`, 1),
		strings.Replace(realGPUNodeContainerdConf, "pause:3.10.2", "pause:3.9", 1),
		strings.Replace(realGPUNodeContainerdConf, "SystemdCgroup = true", "SystemdCgroup = false", 1),
		// 键还在、但被挪进了别的表：只排序不挂表路径的归一化会漏掉这种。
		strings.Replace(realGPUNodeContainerdConf,
			"    disable_apparmor = false\n", "", 1),
	} {
		if benign, _, _ := classifyContainerdDrift(changed, realCPContainerdConf); benign {
			t.Errorf("真差异被归一化吞掉了：\n%s", changed)
		}
	}
}
