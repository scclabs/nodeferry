package setup

// 本文件是"推导结果落盘"的唯一实现：把 Resolve 得到的集群身份写进
// ~/.nodeferry/nodeferry.yaml 的 clusters，并把登记凭据按约定投放。
//
// 为什么住在 setup 而不是命令行层：`config init` 与 `hub init` 都要用它，
// 放在 cli 里就会催生第二份"往配置里塞集群"的代码；而这里本来就是
// "kubeconfig 进、注册表出"的那一半（设计稿 §6.1 的"只有一条路径"）。

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// LandArtifacts 把这次推导出的集群身份落到两个位置：
//
//	~/.nodeferry/kubeconfig/<集群名>.conf   hub 按约定读的登记凭据（身份契约 §5.2）
//	~/.nodeferry/nodeferry.yaml 的 clusters  执行机配置里的集群注册表
//
// 为什么是"加载 nodeferry.yaml 再整体写回"而不是"往文件里追加一段 YAML"：
// 追加会产生重复的键（第二次 append 之后 YAML 里就有两个 clusters），
// 而 YAML 对重复键的处理是"后者生效"——于是配置看起来对、跑起来是另一回事。
//
// nodeferry.yaml 此时可能还不存在（首次配置）：LoadHub 用默认值兜底，
// 写出来的骨架缺 listen.address，由 `hub init` 或 `config check --role hub` 明确指出。
func LandArtifacts(resolved []Resolved, log *slog.Logger) (hubPath, kubeconfigDir string, err error) {
	kubeconfigDir, err = rolecfg.KubeconfigDir()
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(kubeconfigDir, 0o700); err != nil {
		return "", "", fmt.Errorf("create kubeconfig registry directory %s: %w", kubeconfigDir, err)
	}

	perSource := make(map[string]int, len(resolved))
	for _, r := range resolved {
		dst := filepath.Join(kubeconfigDir, r.Cluster.Name+".conf")
		if err := CopyKubeconfig(r.SourcePath, dst); err != nil {
			return "", "", err
		}
		perSource[r.SourcePath]++
	}
	for src, n := range perSource {
		if n > 1 {
			// 合并过的 kubeconfig（一个文件多套集群）就会走到这里：复制出来的每个文件
			// 都含全部集群，因此 hub 取客户端时必须**按注册表里的集群名选 context**，
			// 不能依赖文件里的 current-context（那会把动作打到另一个集群上）。
			if log != nil {
				log.Warn("one kubeconfig holds several clusters: copies contain all of them, "+
					"hub must select the context by cluster name",
					"source", src, "clusters", n)
			}
		}
	}

	loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
	if err != nil {
		return "", "", err
	}
	h := loaded.Config
	for _, r := range resolved {
		UpsertCluster(&h.Clusters, r.Cluster)
	}
	if err := h.Save(loaded.Path); err != nil {
		return "", "", err
	}
	return loaded.Path, kubeconfigDir, nil
}

// UpsertCluster 按集群名替换或追加。
//
// 用"替换"而不是"追加"的原因：同一套集群的 kubeconfig 可能被重新生成（换了控制面 IP、
// 换了 CA），此时注册表里应当只有一条新记录；追加会让 registry 因为"集群名重复"而拒绝，
// 把一个正常的更新变成需要人工编辑配置的故障。
func UpsertCluster(list *[]registry.Cluster, c registry.Cluster) {
	for i := range *list {
		if (*list)[i].Name == c.Name {
			(*list)[i] = c
			return
		}
	}
	*list = append(*list, c)
}

// CopyKubeconfig 把登记凭据复制到约定位置。
//
// 已存在且内容相同视为已完成（重跑 init 不该被自己上次的产物拦住）；
// 内容不同则拒绝：那可能是运维手工换过的凭据，覆盖它等于悄悄换掉"这份配置是谁的"。
func CopyKubeconfig(src, dst string) error {
	if src == "" {
		return fmt.Errorf("cluster credentials have no source file (to be written to %s): an empty Resolved.SourcePath means the derivation step dropped the source", dst)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read kubeconfig %s: %w", src, err)
	}
	if old, err := os.ReadFile(dst); err == nil {
		if bytes.Equal(old, data) {
			return nil
		}
		return fmt.Errorf("%s already exists and differs from %s: not overwriting (it may be credentials replaced manually by operations). "+
			"to update it, delete it first", dst, src)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to check whether %s exists: %w", dst, err)
	}
	// 0600：kubeconfig 里含客户端证书与私钥，权限与 hub 的私钥同级。
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", dst, err)
	}
	return nil
}
