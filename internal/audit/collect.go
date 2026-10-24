package audit

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// ControlPlaneRoleLabel 用来区分控制面与计算节点。
const ControlPlaneRoleLabel = "node-role.kubernetes.io/control-plane"

// ClusterState 是一套集群的采集结果；任何子项失败都记录在自己的 Err 字段里。
type ClusterState struct {
	Name         string
	Spec         registry.Cluster
	SSHReachable bool
	SSHErr       error
	CAActual     string
	CAErr        error
	// CAFromKubeconfig 是 SSH 读到的 admin.conf 里信任的 CA 指纹，
	// 与 CAActual（控制面文件 /etc/kubernetes/ssl/ca.crt）应当一致；不一致说明读了别的 kubeconfig。
	CAFromKubeconfig string
	ReadyZ           string
	ReadyZErr        error
	Nodes            []corev1.Node
	NodesErr         error
	ClientErr        error
	// TokenResidue 是控制面上遗留的 join-env 文件（含明文 bootstrap token）。
	TokenResidue    []string
	TokenResidueErr error
}

// NodeState 是一台节点的事实（Err 非空表示采集失败）。
type NodeState struct {
	Cluster string
	Name    string
	IP      string
	Facts   nodefacts.Facts
	Err     error
}

// LocalState 是执行机自身的卫生信息（通常就是某台控制面）。
type LocalState struct {
	Hostname   string
	DiskFreeMB int
	BackupMB   int
	LogsMB     int
	StagingMB  int
	JobsCount  int
}

// Thresholds 是巡检判定阈值（从配置注入，让 Check 保持纯函数、便于单测）。
type Thresholds struct {
	CertWarnDays  int
	CertFailDays  int
	MinDiskMB     int
	BackupWarnMB  int
	StagingWarnMB int
}

// State 是一次巡检的完整输入快照。
type State struct {
	CollectedAt time.Time
	// CollectElapsed 是整轮采集耗时（集群侧 + 节点侧），供 JSON 消费与慢巡检排查。
	CollectElapsed time.Duration
	Clusters       []ClusterState
	Nodes          []NodeState
	Local          LocalState
	Thresholds     Thresholds
}

// CollectOptions 控制采集行为。
type CollectOptions struct {
	Config   config.Config
	Registry *registry.Registry
	SSH      *sshx.Client
	Log      *slog.Logger
	// SkipNodes 只采集集群侧（用于 --no-node-ssh 或快速巡检）。
	SkipNodes bool
	// OnlyNodes 非空时只采集这些 IP 的节点事实。
	OnlyNodes []string
}

// Collect 并发采集全部事实。采集失败不会中断整体巡检：错误被记录到 State，
// 由对应 Check 转成 FAIL/WARN —— "取不到数"永远是显式结论，不是沉默。
func Collect(ctx context.Context, opts CollectOptions) *State {
	started := time.Now()
	st := &State{
		CollectedAt: time.Now(),
		Thresholds: Thresholds{
			CertWarnDays:  opts.Config.Audit.CertWarnDays,
			CertFailDays:  opts.Config.Audit.CertFailDays,
			MinDiskMB:     opts.Config.Audit.MinDiskMB,
			BackupWarnMB:  opts.Config.Audit.BackupWarnMB,
			StagingWarnMB: opts.Config.Audit.StagingWarnMB,
		},
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	sem := make(chan struct{}, max(1, opts.Config.SSH.Concurrency))

	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, spec := range opts.Registry.All() {
		spec := spec
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cs := collectCluster(ctx, opts, spec, log)
			mu.Lock()
			st.Clusters = append(st.Clusters, cs)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(st.Clusters, func(i, j int) bool { return st.Clusters[i].Name < st.Clusters[j].Name })

	// 节点侧：worker = 非控制面节点。
	if !opts.SkipNodes {
		type target struct{ cluster, name, ip string }
		var targets []target
		for _, cs := range st.Clusters {
			for _, n := range cs.Nodes {
				if _, isCP := n.Labels[ControlPlaneRoleLabel]; isCP {
					continue
				}
				ip := cluster.NodeInternalIP(n)
				if ip == "" {
					mu.Lock()
					st.Nodes = append(st.Nodes, NodeState{
						Cluster: cs.Name, Name: n.Name,
						Err: errors.New("节点没有 InternalIP 地址，无法直连采集"),
					})
					mu.Unlock()
					continue
				}
				targets = append(targets, target{cs.Name, n.Name, ip})
			}
		}
		sort.Slice(targets, func(i, j int) bool {
			if targets[i].cluster != targets[j].cluster {
				return targets[i].cluster < targets[j].cluster
			}
			return targets[i].ip < targets[j].ip
		})
		for _, t := range targets {
			if len(opts.OnlyNodes) > 0 && !contains(opts.OnlyNodes, t.ip) {
				continue
			}
			t := t
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				facts, err := nodefacts.Collect(ctx, opts.SSH, t.ip)
				mu.Lock()
				st.Nodes = append(st.Nodes, NodeState{Cluster: t.cluster, Name: t.name, IP: t.ip, Facts: facts, Err: err})
				mu.Unlock()
			}()
		}
		wg.Wait()
		sort.Slice(st.Nodes, func(i, j int) bool {
			if st.Nodes[i].Cluster != st.Nodes[j].Cluster {
				return st.Nodes[i].Cluster < st.Nodes[j].Cluster
			}
			return st.Nodes[i].IP < st.Nodes[j].IP
		})
	}

	st.Local = collectLocal(opts.Config.ToolsDir)
	st.CollectElapsed = time.Since(started)
	return st
}

func collectCluster(ctx context.Context, opts CollectOptions, spec registry.Cluster, log *slog.Logger) ClusterState {
	cs := ClusterState{Name: spec.Name, Spec: spec}

	if err := opts.SSH.Probe(ctx, spec.APIServer); err != nil {
		cs.SSHErr = err
		return cs
	}
	cs.SSHReachable = true

	if fp, err := remoteCAFingerprint(ctx, opts.SSH, spec.APIServer); err != nil {
		cs.CAErr = err
	} else {
		cs.CAActual = fp
	}

	client, err := cluster.FromControlPlane(ctx, opts.SSH, spec.Name, spec.APIServer, opts.Config.SSH.CommandTimeout.Std())
	if err != nil {
		cs.ClientErr = err
		return cs
	}
	if z, err := client.ReadyZ(ctx); err != nil {
		cs.ReadyZErr = err
	} else {
		cs.ReadyZ = strings.TrimSpace(z)
	}
	if nodes, err := client.Nodes(ctx); err != nil {
		cs.NodesErr = err
	} else {
		cs.Nodes = nodes
	}
	cs.CAFromKubeconfig = client.CAFingerprint()

	// 控制面卫生：join 流程会在控制面短暂写入含明文 token 的 env 文件，用完必须删除。
	if files, err := tokenResidue(ctx, opts.SSH, spec.APIServer, opts.Config.ToolsDir); err != nil {
		cs.TokenResidueErr = err
	} else {
		cs.TokenResidue = files
	}
	return cs
}

// tokenResidue 列出控制面上遗留的 join-env / .join-env 文件（含明文 bootstrap token）。
func tokenResidue(ctx context.Context, ex *sshx.Client, host, toolsDir string) ([]string, error) {
	dir := strings.TrimRight(strings.TrimSpace(toolsDir), "/")
	if dir == "" {
		dir = "/root/tools"
	}
	script := fmt.Sprintf("ls -1 %s/join-env-*.sh %s/.join-env-*.sh 2>/dev/null; exit 0",
		sshx.ShellQuote(dir), sshx.ShellQuote(dir))
	res, err := ex.RunScript(ctx, host, script)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return out, nil
}

// remoteCAFingerprint 读取控制面 /etc/kubernetes/ssl/ca.crt 并算指纹。
func remoteCAFingerprint(ctx context.Context, ex *sshx.Client, host string) (string, error) {
	res, err := ex.Run(ctx, host, "base64", "-w0", "/etc/kubernetes/ssl/ca.crt")
	if err != nil {
		return "", fmt.Errorf("读取 %s 的 CA: %w", host, err)
	}
	pem, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil {
		return "", fmt.Errorf("解码 %s 的 CA: %w", host, err)
	}
	return nodefacts.FingerprintFromCertPEM(pem)
}

func collectLocal(toolsDir string) LocalState {
	host, _ := os.Hostname()
	return LocalState{
		Hostname:   host,
		DiskFreeMB: diskFreeMB(toolsDir),
		BackupMB:   dirSizeMB(filepath.Join(toolsDir, "backup")),
		LogsMB:     dirSizeMB(filepath.Join(toolsDir, "logs")),
		StagingMB:  dirSizeMB(filepath.Join(toolsDir, "staging")),
		JobsCount:  countDirs(filepath.Join(toolsDir, "jobs")),
	}
}

// diskFreeMB 返回该路径所在文件系统的可用空间（MB）；路径不存在时逐级上溯。
func diskFreeMB(path string) int {
	if path == "" {
		path = "/"
	}
	for {
		if _, err := os.Stat(path); err == nil {
			return freeSpaceMB(path)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return 0
		}
		path = parent
	}
}

func freeSpaceMB(path string) int {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0
	}
	return int(uint64(st.Bavail) * uint64(st.Bsize) / (1024 * 1024))
}

func dirSizeMB(dir string) int {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return int(total / (1024 * 1024))
}

func countDirs(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			n++
		}
	}
	return n
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
