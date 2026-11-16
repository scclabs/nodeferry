package hub

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/contract"
)

// 本文件把"目标集群控制面现取的运行时配置"装成 prep 的参数（契约 contract-actions.md §2.2）。
//
// 三条必须守住的约束，这里就是它们的落点：
//
//  1. **现取**：值从目标集群控制面的原始文件读一次，不落盘、不保存、不刷新（没有"副本"这个概念）。
//     读法一律经 internal/cluster 的只读 Pod 接缝——hub 自己**不许** os.ReadFile 任何集群侧文件
//     （hub 跑在执行机上，那台机器上根本没有目标集群的文件）。
//  2. **粒度**：每批次每个目标集群一次，批次内复用（见 runtimeConfigCache）。
//  3. **拿不到就别下发**：取用失败返回错误（调用方会把这一台记成失败并停手），只有在"目标集群
//     本来就没什么可取的"时才下发 nil。理由：agent 侧的 prep 会拿这份配置去改 containerd，
//     半份配置比不跑更糟（internal/agent/actions/prep.go 对空 config.toml 是硬拒绝）。
//
// 缓存丢了会怎样：**什么也不会错**，只是下一次现取。缓存只是同一批次里"别把同一份配置取 N 次"
// 的省事手段，不是任何判据的输入——所以它只在内存里活一个批次，进程重启/批次结束即消失。

const (
	// runtimeConfigTomlPath 是现取的第一个目标：控制面宿主机上相对根目录的路径。
	// 与旧实现 internal/move/steps.go 的 tar 清单逐项一致（那里也是这两项）。
	runtimeConfigTomlPath = "etc/containerd/config.toml"
	// runtimeCertsDPath 是现取的第二个目标（目录）。
	runtimeCertsDPath = "etc/containerd/certs.d"
	// runtimeCertsDHostsTOML 是 certs.d 下真正要被下发的文件名。
	runtimeCertsDHostsTOML = "hosts.toml"
	// clipNoteBytes 是容器诊断文本进错误信息前的截断长度（按字节，但截断点会退到字符边界）。
	clipNoteBytes = 300
)

// runtimeFetchFunc 是"按集群名现取一份运行时配置"。
//
// 抽成函数值（而不是直接调 s.fetchRuntimeConfig）是为了让"每批次每集群只取一次"这条判据
// 能单独测：集群 API 在单测里起不来，而这条判据错的表现是"N 台机器各取一份"或"一份都没取"。
type runtimeFetchFunc func(ctx context.Context, clusterName string) (runtimeSnapshot, error)

// runtimeSnapshot 是一次现取的结果。
type runtimeSnapshot struct {
	// Runtime 为 nil 表示**目标集群本来就没什么可取的**（控制面上既没有 config.toml 也没有
	// certs.d）——这不是失败。agent 收到 nil 会记一条 Skipped 并保持节点现状
	// （internal/agent/actions/prep.go 的 `if args.Runtime == nil` 分支）。
	Runtime *contract.RuntimeConfig
	// Ignored 是"取到了但不下发"的条目（certs.d 下的证书文件、certs.d 根下的 hosts.toml 等）。
	// 由调用方写进日志：静默丢东西与"没取到"在排障时长得一模一样。
	Ignored []string
}

// runtimeConfigEntry 是缓存里的一格。错误也缓存：同一批次里 N 台机器面对的是同一个目标集群、
// 同一批文件，"这台失败、那台重试"只会把一次集群侧故障放大成 N 次 API 尝试，而错误内容完全一样。
type runtimeConfigEntry struct {
	snap runtimeSnapshot
	err  error
}

// runtimeConfigCache 是"每批次每个目标集群取一次"的缓存（契约 §2.2 的取用粒度）。
//
// 为什么放在批次上而不是 hub 全局：批次是"新鲜度"的自然单位（契约 §2.2 的原话）。放全局
// 就等于跨批次复用，那是契约明令排除的"腐烂"方案；放在 hub 上的一个全局 sync.Map 只是把
// 同一个东西换了个地方，还多了一个"谁负责清"的问题。
type runtimeConfigCache struct {
	mu      sync.Mutex
	fetch   runtimeFetchFunc
	entries map[string]runtimeConfigEntry
}

// get 返回某个集群的运行时配置，第一次调用触发取值。
//
// 取值**持锁**进行：同一批次里多台机器同时进 prep 时，第一台取、其余等它的结果。
// 不持锁的话 N 台会各发一次 API（"每批次每集群一次"当场破功），而这里本来也不要求并发——
// prep 有写入拍许可（limits.prepConcurrency），同一时刻在跑的 prep 本来就是少数几台。
func (c *runtimeConfigCache) get(ctx context.Context, clusterName string) (runtimeSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[clusterName]; ok {
		return e.snap, e.err
	}
	snap, err := c.fetch(ctx, clusterName)
	c.entries[clusterName] = runtimeConfigEntry{snap: snap, err: err}
	return snap, err
}

// runtimeConfigCacheFor 取（必要时先建）本批次的运行时配置缓存。
//
// 已存在就直接用（b.runtime 留作预置口）。第一次创建时才把取值函数装进去：生产路径是
// s.runtimeFetch = s.fetchRuntimeConfig（见 server.go），单测换掉这个字段即可（集群 API 在
// 单测里起不来，而“取几次”这条判据必须能测）。
func (b *batch) runtimeConfigCacheFor(fetch runtimeFetchFunc) *runtimeConfigCache {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.runtime == nil {
		b.runtime = &runtimeConfigCache{fetch: fetch, entries: map[string]runtimeConfigEntry{}}
	}
	return b.runtime
}

// prepArgs 是 run.go 里 argsFor 的接线点。
//
// 它只做转交：装配的全部判据都在 buildPrepArgs（接线点里不放任何判据，"改哪一处"才不会分叉）。
func (s *Server) prepArgs(ctx context.Context, b *batch) (contract.PrepArgs, error) {
	return s.buildPrepArgs(ctx, b)
}

// buildPrepArgs 按批次装配 prep 的参数（契约 §2.2）：目标集群现取一次，批次内所有机器复用。
//
// 取值失败**返回错误**：调用方（runNodePipeline）会把这一台记成失败并停手。这是刻意的——
// prep 拿着半份运行时配置去改 containerd，比这一台不跑更糟。
func (s *Server) buildPrepArgs(ctx context.Context, b *batch) (contract.PrepArgs, error) {
	snap, err := b.runtimeConfigCacheFor(s.runtimeFetch).get(ctx, b.spec.ToCluster)
	if err != nil {
		return contract.PrepArgs{}, err
	}
	return contract.PrepArgs{Runtime: snap.Runtime}, nil
}

// fetchRuntimeConfig 是生产路径：从注册表里的目标集群取一份运行时配置。
//
// 控制面选**注册表里的 apiServer**（它缺省就是 controlPlanes 的第一个，见 registry.New）：
// 那是这套凭据当初登记时对着的那台，另外挑一台只会多一个"为什么是它"的问题。
// 注册表里存的是 **IP**，而 Pod 要按 **节点名** 钉住，所以先用 NodeByIP 换一次。
func (s *Server) fetchRuntimeConfig(ctx context.Context, clusterName string) (runtimeSnapshot, error) {
	cu, err := s.reg.Get(clusterName)
	if err != nil {
		return runtimeSnapshot{}, fmt.Errorf("prep needs the target cluster's runtime config fetched now, but %w", err)
	}
	cli, err := s.clusters.client(s.cfg, clusterName)
	if err != nil {
		return runtimeSnapshot{}, err
	}
	node, err := cli.NodeByIP(ctx, cu.APIServer)
	if err != nil {
		return runtimeSnapshot{}, fmt.Errorf("failed to find the node by control-plane address %s in target cluster %s: %w", clusterName, cu.APIServer, err)
	}
	if node == nil {
		return runtimeSnapshot{}, fmt.Errorf("target cluster %s has no node with InternalIP %s (apiServer / controlPlanes in the registry do not match the cluster's current state): "+
			"first confirm this control-plane node is still in the cluster, then re-register it with `nodeferry config init <kubeconfig>`", clusterName, cu.APIServer)
	}

	res, err := cli.ReadHostArchive(ctx, cluster.ReadHostPathsRequest{
		Node:  node.Name,
		Paths: []string{runtimeConfigTomlPath, runtimeCertsDPath},
	})
	// 删除失败（尽力而为的收尾）在**两条路径上**都要留痕：配置拿到没拿到与“Pod 删没删掉”是两件事，
	// 而后者出问题时只会在集群里表现为“多了一个已退出的 Pod”——没有日志就等于没发生。
	if res.Cleanup != nil {
		s.log.Warn("failed to delete read-only pod after fetching runtime config", "cluster", clusterName, "node", node.Name, "err", res.Cleanup)
	}
	if err != nil {
		return runtimeSnapshot{}, fmt.Errorf("failed to fetch runtime config now from control-plane %s (%s) of target cluster %s: %w", clusterName, node.Name, cu.APIServer, err)
	}

	files, err := cluster.ParseHostTar(res.Tar)
	if err != nil {
		return runtimeSnapshot{}, fmt.Errorf("the archive retrieved from control-plane %s of target cluster %s cannot be parsed (%w); container diagnostics: %s",
			clusterName, node.Name, err, clipNote(res.Note))
	}
	loc := runtimeLocation{cluster: clusterName, node: node.Name, apiServer: cu.APIServer}
	snap, err := runtimeSnapshotFrom(files, loc, res)
	if err != nil {
		return runtimeSnapshot{}, err
	}
	if len(snap.Ignored) > 0 {
		s.log.Warn("target cluster certs.d has entries that are not distributed (RuntimeConfig only carries hosts.toml)",
			"cluster", clusterName, "node", node.Name, "ignored", strings.Join(snap.Ignored, ", "))
	}
	cfgBytes, certsN := 0, 0
	if snap.Runtime != nil {
		cfgBytes, certsN = len(snap.Runtime.ConfigTOML), len(snap.Runtime.CertsD)
	}
	s.log.Info("fetched target cluster runtime config", "cluster", clusterName, "node", node.Name,
		"configTomlBytes", cfgBytes, "certsD", certsN,
		"nothingToTake", snap.Runtime == nil)
	return snap, nil
}

// runtimeLocation 是错误信息里要指明的"哪儿"。
type runtimeLocation struct {
	cluster   string
	node      string
	apiServer string
}

func (l runtimeLocation) String() string {
	return fmt.Sprintf("control-plane %s (%s) of target cluster %s", l.cluster, l.node, l.apiServer)
}

// runtimeSnapshotFrom 把控制面上取回的文件映射成 prep 的下发体（纯函数：判据全在这里，
// 便于用一份手工构造的 tar 把"取到什么 ⇒ 下发什么"钉死）。
//
// **CertsD 的键形状以 agent 侧消费点为准**：键是 registry **前缀**（certs.d 之下的相对目录），
// 不含文件名。依据是 internal/agent/actions/prep.go:452 的
//
//	return path.Join(prepCertsDir, clean, prepHostsTOMLName), nil
//
// —— 它把键当目录名再拼 `/hosts.toml`，所以键写成 `docker.io/hosts.toml` 会变成
// `certs.d/docker.io/hosts.toml/hosts.toml`。agent 侧的测试也把这一点钉住了
// （internal/agent/actions/prep_test.go:449 用键 `registry.example.com/proj` 写到
// `certs.d/registry.example.com/proj/hosts.toml`）。
func runtimeSnapshotFrom(files map[string][]byte, loc runtimeLocation, res cluster.HostArchive) (runtimeSnapshot, error) {
	var ignored []string
	certs := map[string][]byte{}
	for name, content := range files {
		rel, ok := strings.CutPrefix(name, runtimeCertsDPath+"/")
		if !ok {
			continue // only care about things under certs.d (config.toml is handled separately)
		}
		prefix, ok := strings.CutSuffix(rel, "/"+runtimeCertsDHostsTOML)
		if !ok {
			// 证书文件（ca.crt / client.crt …）与 certs.d 根下的 hosts.toml 都走这里：
			// RuntimeConfig 只表达"前缀 → hosts.toml"，表达不了的那些必须报出来而不是静默丢。
			ignored = append(ignored, name)
			continue
		}
		if err := checkCertsDPrefix(prefix); err != nil {
			return runtimeSnapshot{}, fmt.Errorf("%s on %s cannot be dispatched to the agent (%w): the agent builds in-node paths from the same prefix, "+
				"passing it through would only make the agent reject the whole thing with \"invalid certs.d prefix\"", loc, name, err)
		}
		certs[prefix] = content
	}

	// 日志里的顺序要稳定（条目来自 map，遍历顺序是随机的）：否则每跑一次日志都不一样，
	// 对不上账的时候没人分得清“少了一条”与“换了个顺序”。
	slices.Sort(ignored)
	cfg, hasConfig := files[runtimeConfigTomlPath]
	switch {
	case hasConfig:
		// 有 config.toml 就下发。certs.d 为空是**正常形态**：kubespray 之外的 kubeadm 控制面
		// 通常没有 certs.d（没配镜像加速），而 config.toml 才是必须与目标集群对齐的那一份
		// （sandbox 镜像、config_path 都在里面）。所以这里绝不因为"没有 certs.d"就整份不发。
		if len(certs) == 0 {
			certs = nil
		}
		return runtimeSnapshot{Runtime: &contract.RuntimeConfig{ConfigTOML: cfg, CertsD: certs}, Ignored: ignored}, nil
	case len(certs) > 0:
		// 只有 certs.d、没有 config.toml：**不能**下发半份。agent 侧对空 config.toml 是硬拒绝
		// （空配置会让 containerd 起不来），把半份发下去等于让每台机器都在 prep 上失败，
		// 而且失败原因看起来像"节点的问题"。这里直接说清是目标集群这边缺东西。
		return runtimeSnapshot{}, fmt.Errorf("%s only has %s (%d prefixes), no %s: prep must dispatch the target cluster's containerd config as a whole; without it the agent rejects the empty config; "+
			"first confirm whether this control plane's container runtime is containerd and whether the config file is at another path (%s)",
			loc, runtimeCertsDPath, len(certs), runtimeConfigTomlPath, whyAbsent(res, runtimeConfigTomlPath))
	default:
		// 两者都没有 = "目标集群本来就没什么可取的"：这台控制面不是 containerd 装的（或运行时配置
		// 在别处）。**不是失败**——下发 nil，agent 会记一条 Skipped 并保持节点现状。
		return runtimeSnapshot{Runtime: nil, Ignored: ignored}, nil
	}
}

// checkCertsDPrefix 挡住 agent 会拒绝的前缀。
//
// 判据与 internal/agent/actions/prep.go 的 prepCertsHostsPath 一致：非空、相对、不含 `..`。
// 归档是我们自己让 tar 在 certs.d 里打出来的，正常情况下不会出现这些形态；但"正常不会出现"
// 不是判据——真出现了，在下发前报错比让 100 台机器各报一次错便宜。
func checkCertsDPrefix(prefix string) error {
	clean := path.Clean(prefix)
	if clean != prefix || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return fmt.Errorf("invalid certs.d prefix %q", prefix)
	}
	return nil
}

// whyAbsent 说明某个路径"为什么不在归档里"。
//
// 容器里的 `[ -e ]` 是唯一能分辨"不存在"与"存在但读不了"的地方：tar 对这两种情况的输出都是
// 一行 stderr（而 stderr 混在日志里，我们只当排障文本用）。运维的动作完全不同——前者要去看
// 这台控制面是不是 containerd 装的，后者要去查权限。
func whyAbsent(res cluster.HostArchive, hostRelPath string) string {
	for _, p := range res.Missing {
		if p == hostRelPath {
			return "this path does not exist on the host"
		}
	}
	return "this path exists on the host, but tar could not add it to the archive (most likely a read permission issue)"
}

// clipNote 截断容器的诊断文本，避免把一片噪声刷进错误信息。
func clipNote(note string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return "(the container reported no errors)"
	}
	if len(note) > clipNoteBytes {
		// 按字节截断会把一个 UTF-8 字符劈成两半：错误信息里冒出 U+FFFD 会让人以为文件名坏了。
		cut := clipNoteBytes
		for cut > 0 && !utf8.RuneStart(note[cut]) {
			cut--
		}
		return note[:cut] + "…"
	}
	return note
}
