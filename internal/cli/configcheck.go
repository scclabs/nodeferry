package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// 两个角色的名字。CLI 只认这两个，别的一律当用法错误。
//
// 没有第三个：执行机上的 move / status / hub dispatch 读的就是 hub 那一份
// nodeferry.yaml（见 internal/rolecfg 包注释），因此不存在"move 角色的配置"。
var roleNames = []string{"hub", "agent"}

// roleCheck 是一次"这个角色的配置能不能用"的结果。
//
// 它把**来源**也带上：配置排查的第一句话永远是"你读的是哪个文件"，
// 而默认落点会随 $HOME 变，靠调用方自己拼路径迟早会与实现漂移。
type roleCheck struct {
	Role   string
	Path   string
	Exists bool
	Err    error
}

// newConfigCheckCmd 检查两台机器的配置（hub/agent）。
//
// 它与 `config init` 是配套的：init 生成骨架，check 回答"现在这份能不能跑"。
// 不带 --role 时两个都查一遍，因为"改了 nodeferry.yaml 却忘了 agent.yaml"很常见。
func (a *App) newConfigCheckCmd() *cobra.Command {
	var role string
	cmd := &cobra.Command{
		Use:   "check",
		Short: "检查两台机器的配置能不能用",
		Long: `按机器读取各自的配置文件并整体校验，一次报出所有问题。

两个文件（默认都在 ~/.nodeferry/ 下，可用 $HOME 改变落点）：
  nodeferry.yaml   执行机：hub 的监听、CA、名单、集群注册表、护栏 + move/status 的提交 socket 与超时
  agent.yaml       节点：hub 地址、信任锚、状态目录、心跳

文件不存在**不算错**：那是"还没生成配置"的正常状态，此时用默认值继续，
由校验决定这份默认配置能不能跑。所以 nodeferry.yaml 不存在时会失败（默认值凑不出
一个能跑的 hub：没有 listen.address），而 agent.yaml 不存在时能通过（默认值就是可用的）。

配置文件是严格解析的：写错的键、别的机器的键都会被拒绝，不会被静默忽略。

退出码：0 全部可用；1 有角色不可用；2 用法错误。`,
		Args: noArgs,
		// 这条命令必须能在"配置还没生成/已损坏"时使用：它就是用来回答这个问题的。
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			roles := roleNames
			if role != "" {
				if !slices.Contains(roleNames, role) {
					return usagef("--role 只认 %v，实际 %q", roleNames, role)
				}
				roles = []string{role}
			}

			var bad int
			for _, r := range roles {
				got := a.checkRole(r)
				state := "文件存在"
				if !got.Exists {
					state = "文件不存在，用默认值"
				}
				if got.Err == nil {
					fmt.Fprintf(a.Out, "%s: %s（%s）→ 可用\n", got.Role, got.Path, state)
					continue
				}
				bad++
				fmt.Fprintf(a.Out, "%s: %s（%s）→ 不可用\n", got.Role, got.Path, state)
				// 缩进明细：具体原因是多行文本（可能一次列好几个错），不缩进就分不清它属于哪个角色。
				for _, line := range strings.Split(strings.TrimRight(got.Err.Error(), "\n"), "\n") {
					fmt.Fprintf(a.Out, "  %s\n", line)
				}
				if !got.Exists {
					fmt.Fprintln(a.Out, rolecfg.MissingHint(got.Path))
				}
			}
			if bad > 0 {
				// 明细已经按角色打在下面了，这里只给一句总账（避免同一段文本出现两遍）。
				return fmt.Errorf("%d 个角色的配置不可用（明细见上）", bad)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&role, "role", "", "只检查一台机器：hub|agent")
	return cmd
}

// checkRole 加载并校验一个角色。
func (a *App) checkRole(role string) roleCheck {
	switch role {
	case "hub":
		l, err := rolecfg.LoadHub(rolecfg.Options{})
		return roleCheck{Role: "hub", Path: l.Path, Exists: l.Exists, Err: err}
	case "agent":
		l, err := rolecfg.LoadAgent(rolecfg.Options{})
		return roleCheck{Role: "agent", Path: l.Path, Exists: l.Exists, Err: err}
	default:
		// roleNames 是唯一入口，上面的编译期断言保证两者同步；走到这里说明断言被绕过了。
		panic(errors.New("checkRole 不认识角色 " + role))
	}
}

// 编译期断言：checkRole 覆盖了 roleNames 里的每一个角色。
var _ = func() bool {
	for _, r := range roleNames {
		switch r {
		case "hub", "agent":
		default:
			panic(errors.New("roleNames 与 checkRole 不同步: " + r))
		}
	}
	return true
}()
