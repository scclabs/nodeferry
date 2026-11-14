package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/setup"
)

// landRoleArtifacts 把这次推导出的集群身份落到 C/S 重构后的两个位置：
//
//	~/.nodeferry/kubeconfig/<集群名>.conf   hub 按约定读的登记凭据（契约 §5.2）
//	~/.nodeferry/nodeferry.yaml 的 clusters  执行机配置里的集群注册表
//
// 为什么是"加载 nodeferry.yaml 再整体写回"而不是"往文件里追加一段 YAML"：
// 追加会产生重复的键（第二次 append 之后 YAML 里就有两个 clusters），
// 而 YAML 对重复键的处理是"后者生效"——于是配置看起来对、跑起来是另一回事。
//
// nodeferry.yaml 此时可能还不存在（首次配置）：LoadHub 用默认值兜底，
// 写出来的骨架缺 listen.address，这由 `config check --role hub` 明确指出来。
func (a *App) landRoleArtifacts(resolved []setup.Resolved) (hubPath, kubeconfigDir string, err error) {
	kubeconfigDir, err = rolecfg.KubeconfigDir()
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(kubeconfigDir, 0o700); err != nil {
		return "", "", fmt.Errorf("创建登记 kubeconfig 目录 %s: %w", kubeconfigDir, err)
	}

	perSource := make(map[string]int, len(resolved))
	for _, r := range resolved {
		dst := filepath.Join(kubeconfigDir, r.Cluster.Name+".conf")
		if err := copyKubeconfig(r.SourcePath, dst); err != nil {
			return "", "", err
		}
		perSource[r.SourcePath]++
	}
	for src, n := range perSource {
		if n > 1 {
			// 合并过的 kubeconfig（一个文件多套集群）就会走到这里：复制出来的每个文件
			// 都含全部集群，因此 hub 取客户端时必须**按注册表里的集群名选 context**，
			// 不能依赖文件里的 current-context（那会把动作打到另一个集群上）。
			a.Log.Warn("一份 kubeconfig 里有多套集群：复制出的文件都含全部集群，"+
				"hub 取客户端时必须按集群名选 context",
				"source", src, "clusters", n)
		}
	}

	loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
	if err != nil {
		return "", "", err
	}
	h := loaded.Config
	for _, r := range resolved {
		upsertCluster(&h.Clusters, r.Cluster)
	}
	if err := h.Save(loaded.Path); err != nil {
		return "", "", err
	}
	return loaded.Path, kubeconfigDir, nil
}

// upsertCluster 按集群名替换或追加。
//
// 用"替换"而不是"追加"的原因：同一套集群的 kubeconfig 可能被重新生成（换了控制面 IP、
// 换了 CA），此时注册表里应当只有一条新记录；追加会让 registry 因为"集群名重复"而拒绝，
// 把一个正常的更新变成需要人工编辑配置的故障。
func upsertCluster(list *[]registry.Cluster, c registry.Cluster) {
	for i := range *list {
		if (*list)[i].Name == c.Name {
			(*list)[i] = c
			return
		}
	}
	*list = append(*list, c)
}

// copyKubeconfig 把登记凭据复制到约定位置。
//
// 已存在且内容相同视为已完成（重跑 init 不该被自己上次的产物拦住）；
// 内容不同则拒绝：那可能是运维手工换过的凭据，覆盖它等于悄悄换掉"这份配置是谁的"。
func copyKubeconfig(src, dst string) error {
	if src == "" {
		return fmt.Errorf("集群凭据没有来源文件（要写到 %s）：setup.Resolved.SourcePath 为空说明推导阶段漏了来源", dst)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("读取 kubeconfig %s: %w", src, err)
	}
	if old, err := os.ReadFile(dst); err == nil {
		if bytes.Equal(old, data) {
			return nil
		}
		return fmt.Errorf("%s 已存在且内容与 %s 不同：不覆盖（可能是运维手工换过的凭据）。"+
			"确认要更新请先删掉它", dst, src)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("检查 %s 是否存在失败: %w", dst, err)
	}
	// 0600：kubeconfig 里含客户端证书与私钥，权限与 hub 的私钥同级。
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return fmt.Errorf("写 %s: %w", dst, err)
	}
	return nil
}
