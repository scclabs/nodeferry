package move

import "strings"

const (
	bootstrapTokenIDLen     = 6
	bootstrapTokenSecretLen = 16
)

// bootstrapTokenSecretName 由 bootstrap token 反推它在 kube-system 里的 Secret 名。
//
// kubeadm 的 token 形如 `abcdef.0123456789abcdef`：点号前 6 位是 token ID，正是 Secret 名的
// 后缀。**形状不对就返回空串**——调用方据此放弃删除，绝不猜一个名字去删别的 Secret。
func bootstrapTokenSecretName(token string) string {
	id, secret, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || len(id) != bootstrapTokenIDLen || len(secret) != bootstrapTokenSecretLen {
		return ""
	}
	if !isLowerAlnum(id) || !isLowerAlnum(secret) {
		return ""
	}
	return "bootstrap-token-" + id
}

// isLowerAlnum 判断是否只由 kubeadm token 允许的小写字母与数字组成。
func isLowerAlnum(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return s != ""
}

// redactJoinToken 把 kubeadm 输出里 `--token <值>` 的值遮掉。
//
// `kubeadm token create --print-join-command` 打出来的**就是**一条带明文 token 的命令行；
// 任何可能把它的输出写进日志或报错的路径都必须先过这里，否则“token 不落日志”就是一句空话。
func redactJoinToken(s string) string {
	const flag = "--token"
	var b strings.Builder
	for {
		i := strings.Index(s, flag)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i+len(flag)])
		s = s[i+len(flag):]
		// 保留分隔空白，只把值换成 ****：报错信息仍然要能看出命令的结构。
		for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
			b.WriteByte(s[0])
			s = s[1:]
		}
		j := 0
		for j < len(s) && !strings.ContainsRune(" \t\r\n", rune(s[j])) {
			j++
		}
		if j > 0 {
			b.WriteString("****")
		}
		s = s[j:]
	}
}
