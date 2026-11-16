package hub

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"path"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// 本文件覆盖三件事，正好是 runtimeconfig.go 的三段职责：
//   - "归档 → RuntimeConfig"（含 CertsD 的键形状，用一份手工构造的 tar 走完整条链路）；
//   - "什么时候不下发"（nil 与报错的分界）；
//   - "每批次每个目标集群只取一次"（用假 fetch 数调用次数，不需要集群）。

// runtimeTarEntry 是造 tar 用的一条条目。
type runtimeTarEntry struct {
	name    string
	content string
	dir     bool
}

// runtimeTar 手工构造一份 tar（形状与 cluster 侧 `tar -C /host -cf - …` 的产物一致：
// 条目名是相对宿主机根的路径）。
func runtimeTar(t *testing.T, entries ...runtimeTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.content))}
		if e.dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Size = 0
		} else {
			hdr.Typeflag = tar.TypeReg
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("failed to write tar header %s: %v", e.name, err)
		}
		if !e.dir {
			if _, err := tw.Write([]byte(e.content)); err != nil {
				t.Fatalf("failed to write tar content %s: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("failed to finish tar: %v", err)
	}
	return buf.Bytes()
}

func testRuntimeLocation() runtimeLocation {
	return runtimeLocation{cluster: "cluster-b", node: "cp-1", apiServer: "192.0.2.2"}
}

// snapshotFromTar 走的就是生产路径的前半段：归档 → 文件 → RuntimeConfig。
// （生产里的归档来自 cluster.ReadHostArchive，这里用手工 tar 代替，其余完全一致。）
func snapshotFromTar(t *testing.T, archive []byte, res cluster.HostArchive) (runtimeSnapshot, error) {
	t.Helper()
	files, err := cluster.ParseHostTar(archive)
	if err != nil {
		t.Fatalf("failed to parse hand-built tar (the test data itself is wrong): %v", err)
	}
	return runtimeSnapshotFrom(files, testRuntimeLocation(), res)
}

// TestRuntimeSnapshotFromCertsDKeysMatchAgentSide 是本功能最容易写错的一处：
// **CertsD 的键是 certs.d 之下的目录前缀，不带 hosts.toml**。
//
// 依据（agent 侧真正的消费点）：
//   - internal/agent/actions/prep.go:452 `return path.Join(prepCertsDir, clean, prepHostsTOMLName), nil`
//     —— 键被当目录名再拼 `/hosts.toml`；
//   - internal/agent/actions/prep_test.go:449 用键 `registry.example.com/proj` 写到
//     `/etc/containerd/certs.d/registry.example.com/proj/hosts.toml`。
//
// 键若写成 `docker.io/hosts.toml`，agent 会写到 `…/certs.d/docker.io/hosts.toml/hosts.toml`：
// 文件写成功了，containerd 却永远读不到它——这类错误在节点上表现为"镜像拉不下来"，
// 极难反推到 hub 的键形状上。
func TestRuntimeSnapshotFromCertsDKeysMatchAgentSide(t *testing.T) {
	archive := runtimeTar(t,
		runtimeTarEntry{name: "etc/containerd/config.toml", content: "version = 3\n"},
		runtimeTarEntry{name: "etc/containerd/certs.d", dir: true},
		runtimeTarEntry{name: "etc/containerd/certs.d/hosts.toml", content: "server = \"https://root\"\n"},
		runtimeTarEntry{name: "etc/containerd/certs.d/docker.io/hosts.toml", content: "server = \"https://mirror.example.com\"\n"},
		runtimeTarEntry{name: "etc/containerd/certs.d/registry.k8s.io/hosts.toml", content: "server = \"https://registry.k8s.io\"\n"},
		runtimeTarEntry{name: "etc/containerd/certs.d/registry.example.com/proj/hosts.toml", content: "server = \"https://nested\"\n"},
		runtimeTarEntry{name: "etc/containerd/certs.d/registry.k8s.io/ca.crt", content: "PEM"},
	)

	snap, err := snapshotFromTar(t, archive, cluster.HostArchive{})
	if err != nil {
		t.Fatalf("normal archive must not error: %v", err)
	}
	if snap.Runtime == nil {
		t.Fatal("with config.toml the runtime config must be dispatched")
	}
	if got := string(snap.Runtime.ConfigTOML); got != "version = 3\n" {
		t.Fatalf("config.toml content is wrong: %q", got)
	}

	const agentCertsDir = "/etc/containerd/certs.d"
	want := map[string]string{
		"docker.io":                 "server = \"https://mirror.example.com\"\n",
		"registry.k8s.io":           "server = \"https://registry.k8s.io\"\n",
		"registry.example.com/proj": "server = \"https://nested\"\n",
	}
	if len(snap.Runtime.CertsD) != len(want) {
		t.Fatalf("CertsD key set is wrong: got %v, expected %v", keysOfBytes(snap.Runtime.CertsD), want)
	}
	for prefix, content := range want {
		got, ok := snap.Runtime.CertsD[prefix]
		if !ok {
			t.Fatalf("missing prefix %q (actual keys: %v)", prefix, keysOfBytes(snap.Runtime.CertsD))
		}
		if string(got) != content {
			t.Fatalf("hosts.toml content for prefix %q is wrong: %q", prefix, got)
		}
		if strings.HasSuffix(prefix, "/"+runtimeCertsDHostsTOML) || prefix == runtimeCertsDHostsTOML {
			t.Fatalf("key %q also carries a file name: the agent builds the directory name from this key (see this test's comment)", prefix)
		}
		// agent 侧的落点（与 prep.go:452 的表达式同形）：键是目录，文件名由 agent 拼。
		if got := path.Join(agentCertsDir, prefix, "hosts.toml"); !strings.HasPrefix(got, agentCertsDir+"/") {
			t.Fatalf("the location built from prefix %q escapes certs.d: %q", prefix, got)
		}
	}

	// certs.d 根下的 hosts.toml 与证书文件都下发不了（RuntimeConfig 只表达"前缀 → hosts.toml"）。
	// 它们必须被报出来：静默丢东西与"没取到"在排障时长得一样。
	joined := strings.Join(snap.Ignored, ",")
	for _, wantIgnored := range []string{"etc/containerd/certs.d/hosts.toml", "etc/containerd/certs.d/registry.k8s.io/ca.crt"} {
		if !strings.Contains(joined, wantIgnored) {
			t.Fatalf("fetched-but-not-dispatched entries must be reported; missing %q (actual %q)", wantIgnored, joined)
		}
	}
}

func keysOfBytes(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestRuntimeSnapshotFromNoCertsDStillSendsConfigToml：目标控制面**没有 certs.d** 时不等于"没什么可取的"。
//
// 这里有意与"控制面上没有 certs.d ⇒ 整份不下发"的直觉写法分开：没配镜像加速的控制面
// （kubeadm 的常态）本来就没有 certs.d，而 config.toml 才是必须与目标集群对齐的那一份
// （sandbox 镜像、config_path 都在里面）。若此时下发 nil，节点会保持旧集群的 containerd 配置，
// 而 agent 侧对空的 config.toml 是**硬拒绝**（internal/agent/actions/prep.go 的
// "下发的 /etc/containerd/config.toml 内容为空，拒绝覆盖"），所以也不存在"发半份"这个选项。
func TestRuntimeSnapshotFromNoCertsDStillSendsConfigToml(t *testing.T) {
	archive := runtimeTar(t,
		runtimeTarEntry{name: "etc/containerd/config.toml", content: "version = 3\n"},
	)
	snap, err := snapshotFromTar(t, archive, cluster.HostArchive{Missing: []string{runtimeCertsDPath}})
	if err != nil {
		t.Fatalf("only config.toml is a normal shape and must not error: %v", err)
	}
	if snap.Runtime == nil {
		t.Fatal("with config.toml it must be dispatched: no certs.d only means \"no mirror acceleration\", not \"nothing to fetch\"")
	}
	if len(snap.Runtime.CertsD) != 0 {
		t.Fatalf("without certs.d CertsD must be empty, got %v", keysOfBytes(snap.Runtime.CertsD))
	}
}

// TestRuntimeSnapshotFromNothingToTake：控制面上两个路径都不存在 = "目标集群本来就没什么可取的"。
//
// 这不是失败：这台控制面不是 containerd 装的（或运行时配置在别处），下发 nil 之后 agent 会记一条
// Skipped 并保持节点现状（internal/agent/actions/prep.go 的 `if args.Runtime == nil` 分支）。
// 把它当失败会让"搬到一台用别的运行时的集群"变成一件做不了的事。
func TestRuntimeSnapshotFromNothingToTake(t *testing.T) {
	t.Run("empty archive", func(t *testing.T) {
		snap, err := snapshotFromTar(t, runtimeTar(t), cluster.HostArchive{
			Missing: []string{runtimeConfigTomlPath, runtimeCertsDPath},
		})
		if err != nil {
			t.Fatalf("nothing to fetch is not an error: %v", err)
		}
		if snap.Runtime != nil {
			t.Fatalf("nothing to fetch must dispatch nil, got %+v", snap.Runtime)
		}
	})

	t.Run("fetched other files", func(t *testing.T) {
		// 归档里只有无关文件（极端情况下 tar 打到了别的东西）：同样算"没什么可取的"。
		archive := runtimeTar(t, runtimeTarEntry{name: "etc/hosts", content: "127.0.0.1 localhost\n"})
		snap, err := snapshotFromTar(t, archive, cluster.HostArchive{})
		if err != nil {
			t.Fatalf("unrelated files must not be treated as runtime config: %v", err)
		}
		if snap.Runtime != nil {
			t.Fatalf("without config.toml / certs.d nil must be dispatched, got %+v", snap.Runtime)
		}
	})
}

// TestRuntimeSnapshotFromCertsDWithoutConfigTomlFails：只有 certs.d 没有 config.toml 是**错误**。
//
// 理由：能取到 certs.d 说明这台控制面确实用 containerd，但配置本体没读到（路径不同/权限）。
// 此时既不能下发 nil（等于放弃对齐 containerd 配置），也不能下发半份（agent 会拒绝空配置），
// 所以只能让这一台失败并由人来看——错误里必须点明是**目标集群这边**缺文件。
func TestRuntimeSnapshotFromCertsDWithoutConfigTomlFails(t *testing.T) {
	archive := runtimeTar(t,
		runtimeTarEntry{name: "etc/containerd/certs.d/docker.io/hosts.toml", content: "server = \"https://mirror\"\n"},
	)
	_, err := snapshotFromTar(t, archive, cluster.HostArchive{Missing: []string{runtimeConfigTomlPath}})
	if err == nil {
		t.Fatal("with only certs.d it must error; a half config must not be dispatched")
	}
	for _, want := range []string{"cluster-b", "cp-1", runtimeConfigTomlPath, runtimeCertsDPath, "does not exist"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error must name the cluster, control plane and file; missing %q: %v", want, err)
		}
	}
}

// TestRuntimeSnapshotFromRejectsUnsafePrefix：归档里的越界前缀必须在**下发前**被拦住。
//
// 放过去的后果不是"报错"这么轻：agent 侧会以"非法的 certs.d 前缀"整份拒绝，于是 100 台机器
// 各失败一次，而真正的原因（归档里有个 ../）在几百行日志里根本看不出来。
func TestRuntimeSnapshotFromRejectsUnsafePrefix(t *testing.T) {
	archive := runtimeTar(t,
		runtimeTarEntry{name: "etc/containerd/config.toml", content: "version = 3\n"},
		runtimeTarEntry{name: "etc/containerd/certs.d/../../etc/cron.d/hosts.toml", content: "x\n"},
	)
	if _, err := snapshotFromTar(t, archive, cluster.HostArchive{}); err == nil ||
		!strings.Contains(err.Error(), "invalid certs.d prefix") {
		t.Fatalf("an out-of-bounds prefix must error before dispatch, got: %v", err)
	}
}

// TestBuildPrepArgsCachesPerBatchPerCluster 钉住取用粒度：**每批次每个目标集群一次，批次内复用**。
//
// 注入点：把假的 fetch 提前塞进 b.runtime（见 runtimeConfigCacheFor 的注释）。
// 数的是"打了几次集群"——这条判据错了的表现是 N 台机器各起一个只读 Pod，
// 而错误版本在功能上看起来完全正常（只是把失败面放大了 N 倍）。
func TestBuildPrepArgsCachesPerBatchPerCluster(t *testing.T) {
	f := newFixture(t)
	calls := 0
	fetch := func(_ context.Context, name string) (runtimeSnapshot, error) {
		calls++
		return runtimeSnapshot{Runtime: &contract.RuntimeConfig{
			ConfigTOML: []byte("version = 3\n"),
			CertsD:     map[string][]byte{"docker.io": []byte("server = \"https://mirror\"\n")},
		}}, nil
	}
	newCachedBatch := func(id, to string) *batch {
		b := &batch{spec: BatchSpec{ID: id, ToCluster: to}}
		b.runtime = &runtimeConfigCache{fetch: fetch, entries: map[string]runtimeConfigEntry{}}
		return b
	}

	// 同一批次里的两台机器：runNodePipeline 每台各装配一次。
	b := newCachedBatch("b-1", "cluster-b")
	var first *contract.RuntimeConfig
	for i := 0; i < 2; i++ {
		args, err := f.srv.prepArgs(context.Background(), b)
		if err != nil {
			t.Fatalf("failed to assemble prep arguments: %v", err)
		}
		if args.Runtime == nil {
			t.Fatal("both machines in the batch should get the same runtime config")
		}
		if i == 0 {
			first = args.Runtime
		} else if args.Runtime != first {
			t.Fatal("the same batch must reuse one copy (even the pointers should be identical): fetching one per machine violates \"once per batch per cluster\"")
		}
	}
	if calls != 1 {
		t.Fatalf("the same target cluster in one batch should be fetched only once, got %d times", calls)
	}

	// 另一个批次：缓存跟着批次走（契约明确排除"跨批次缓存"，那等于又变回副本）。
	// 顺带覆盖"按集群名分格"：将来一个批次面向两套集群时不会串用另一个集群的配置。
	b2 := newCachedBatch("b-2", "cluster-b")
	if _, err := f.srv.buildPrepArgs(context.Background(), b2); err != nil {
		t.Fatalf("second batch assembly failed: %v", err)
	}
	if calls != 2 {
		t.Fatalf("a new batch must fetch again (not from cache), cumulative %d times", calls)
	}
	if _, err := b2.runtimeConfigCacheFor(fetch).get(context.Background(), "cluster-c"); err != nil {
		t.Fatalf("fetching by cluster name failed: %v", err)
	}
	if calls != 3 {
		t.Fatalf("cache is keyed by cluster name: switching clusters should fetch again, cumulative %d times", calls)
	}
}

// TestBuildPrepArgsFetchFailureIsReturned 确认取不到运行时配置时**返回错误**（而不是下发 nil）。
//
// 这是刻意选的一边：prep 会重启 containerd 并整份改写配置，拿不到目标集群的配置时改一半
// 比不跑更糟。错误只打一次集群也一并钉住：同一批次里 N 台机器面对的是同一个故障。
func TestBuildPrepArgsFetchFailureIsReturned(t *testing.T) {
	f := newFixture(t)
	calls := 0
	fetch := func(_ context.Context, _ string) (runtimeSnapshot, error) {
		calls++
		return runtimeSnapshot{}, errors.New("failed to fetch runtime config now from control plane cp-1 of target cluster cluster-b")
	}
	b := &batch{spec: BatchSpec{ID: "b-1", ToCluster: "cluster-b"}}
	b.runtime = &runtimeConfigCache{fetch: fetch, entries: map[string]runtimeConfigEntry{}}

	for i := 0; i < 3; i++ {
		args, err := f.srv.buildPrepArgs(context.Background(), b)
		if err == nil {
			t.Fatalf("assembly #%d must return an error, got %+v", i+1, args)
		}
		if !strings.Contains(err.Error(), "cluster-b") {
			t.Fatalf("the error must state which cluster: %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("a failure in the same batch should also hit the cluster only once (N machines face the same fault), got %d times", calls)
	}
}

// TestBuildPrepArgsWithoutCacheUsesProductionFetch：没有预置缓存时走的是生产取值函数。
//
// 这条测的是接线本身：fetchRuntimeConfig 要经注册表 + 登记 kubeconfig 拿客户端，
// kubeconfig 不在时必须**报错**（而不是静默返回 nil 让每台机器都"顺利"跑完 prep）。
func TestBuildPrepArgsWithoutCacheUsesProductionFetch(t *testing.T) {
	dir := t.TempDir() // 目录在、文件不在：取值必须在这一步失败
	f := newFixtureWith(t, func(cfg *rolecfg.Hub) { cfg.KubeconfigDir = dir })
	b := &batch{spec: BatchSpec{ID: "b-1", ToCluster: "cluster-b"}}
	_, err := f.srv.buildPrepArgs(context.Background(), b)
	if err == nil {
		t.Fatal("must error when the registered kubeconfig is missing")
	}
	if !strings.Contains(err.Error(), "kubeconfig") {
		t.Fatalf("the error must point at the registered-credentials step, got: %v", err)
	}
}
