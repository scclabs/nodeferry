package cluster

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// 本文件是「bootstrap token 的 API 化」：旧路径 SSH 到控制面跑
// `kubeadm token create --print-join-command`，新路径直接用 API 写一个
// `bootstrap.kubernetes.io/token` Secret——kube-apiserver 自己会认它。
//
// 为什么必须走 API：hub 的整个卖点就是"不 SSH 到控制面"（计划 §2 的边界表）。
// 一张需要 SSH 才能签发的凭据会让 U5 永远删不掉 SSH 链。

// BootstrapToken 是一张已签发的引导 token。
//
// **刻意不实现 String()/MarshalJSON**：这个结构体一旦被 fmt 打印就会把半个集群的
// 准入凭据写进日志。取明文只有一个入口 `Token()`——名字够长，看代码的人不会顺手用它。
type BootstrapToken struct {
	ID     string
	Secret string
	// ExpiresAt 是失效时间：写进 Secret 的 `expiration` 字段，由 kube-apiserver 执行。
	ExpiresAt time.Time
}

// Token 返回 kubeadm 形式的 `<id>.<secret>`（join 命令里用的那一串）。
func (t BootstrapToken) Token() string { return t.ID + "." + t.Secret }

// bootstrapTokenAlphabet 是 kubeadm 允许的字符集（小写字母 + 数字）。
//
// 必须与 kubeadm 一致：kube-apiserver 校验 token 时会按 `[a-z0-9]{6}\.[a-z0-9]{16}` 判。
const bootstrapTokenAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// bootstrapTokenSecretName 是 token 对应的 Secret 名（kubeadm 的约定，
// kubelet 的 bootstrap 认证器就是按这个名字找的）。
func bootstrapTokenSecretName(id string) string { return "bootstrap-token-" + id }

// CreateBootstrapToken 在集群里签发一张引导 token。
//
// 参数：ttl 是有效期（<=0 时取 kubeadm 的默认 24h）；description 会写进 Secret，
// 用来在 `kubectl get secret -n kube-system` 里认领"这是哪一批搬机器签的"。
func (c *Client) CreateBootstrapToken(ctx context.Context, ttl time.Duration, description string) (BootstrapToken, error) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	id, err := randomTokenString(6)
	if err != nil {
		return BootstrapToken{}, err
	}
	secret, err := randomTokenString(16)
	if err != nil {
		return BootstrapToken{}, err
	}
	expires := time.Now().Add(ttl).UTC()
	// 用 stringData（而不是 data）：让 apiserver 负责 base64，代码里就不会出现
	// "我手动编码了但忘了解码"这类只在真机上才暴露的错误。
	data := map[string]string{
		"description":                    description,
		"token-id":                       id,
		"token-secret":                   secret,
		"usage-bootstrap-authentication": "true",
		"usage-bootstrap-signing":        "true",
		// 这个组是 kubeadm 的默认 worker 组：签出来的证书带它，才能被
		// `kubeadm join` 的 CSR 自动批准（否则节点卡在 Pending 等人手动批准）。
		"auth-extra-groups": "system:bootstrappers:kubeadm:default-node-token",
		"expiration":        expires.Format(time.RFC3339),
	}
	obj := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      bootstrapTokenSecretName(id),
			Namespace: metav1.NamespaceSystem,
			Labels:    map[string]string{"nodeferry.io/managed": "true"},
		},
		Type:       corev1.SecretType("bootstrap.kubernetes.io/token"),
		StringData: data,
	}
	if _, err := c.typed.CoreV1().Secrets(metav1.NamespaceSystem).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		return BootstrapToken{}, fmt.Errorf("issue bootstrap token on the target cluster failed (writing kube-system/%s): %w; "+
			"first confirm the kubeconfig on the executing machine can create Secrets in kube-system", bootstrapTokenSecretName(id), err)
	}
	return BootstrapToken{ID: id, Secret: secret, ExpiresAt: expires}, nil
}

// DeleteBootstrapToken 删掉一张引导 token（窗口关闭后的清理）。
//
// 幂等：token 不在了不算失败——清理动作只该有"清干净了"这一种结果。
func (c *Client) DeleteBootstrapToken(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return nil
	}
	err := c.typed.CoreV1().Secrets(metav1.NamespaceSystem).Delete(ctx, bootstrapTokenSecretName(id), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete bootstrap token %s failed: %w", bootstrapTokenSecretName(id), err)
	}
	return nil
}

// randomTokenString 生成 n 个 kubeadm 字母表字符。
//
// 用 crypto/rand 而不是 math/rand：这张凭据能把一台机器接进集群，
// 可预测的 token 等于没有 token。
func randomTokenString(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate bootstrap token failed (reading random bytes): %w", err)
	}
	out := make([]byte, n)
	for i, b := range buf {
		// 62 不是 256 的约数，直接取模会轻微偏斜；token 只要不可预测即可，
		// 这点偏斜不影响安全性（它不是口令哈希）。
		out[i] = bootstrapTokenAlphabet[int(b)%len(bootstrapTokenAlphabet)]
	}
	return string(out), nil
}
