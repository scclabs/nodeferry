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
		Short: "check whether the configuration of two machines is usable",
		Long: `Read each machine's config file and validate it as a whole, reporting all problems at once.

  nodeferry.yaml   exec host: hub listener, CA, roster, cluster registry, guardrails + move/status submit socket and timeouts
  agent.yaml       node: hub address, trust anchor, state directory, heartbeat

A missing file is not an error (defaults are used): nodeferry.yaml defaults cannot form a runnable hub, so it fails;
agent.yaml defaults are usable, so it passes. Config is parsed strictly: misspelled keys are rejected, not silently ignored.

Exit codes: 0 usable; 1 a role is unusable; 2 usage error`,
		Args: noArgs,
		// 这条命令必须能在"配置还没生成/已损坏"时使用：它就是用来回答这个问题的；只校验全局标志。
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.prepare() },
		RunE: func(cmd *cobra.Command, _ []string) error {
			roles := roleNames
			if role != "" {
				if !slices.Contains(roleNames, role) {
					return usagef("--role accepts only %v, got %q", roleNames, role)
				}
				roles = []string{role}
			}

			var bad int
			for _, r := range roles {
				got := a.checkRole(r)
				state := "file present"
				if !got.Exists {
					state = "file missing, using defaults"
				}
				if got.Err == nil {
					fmt.Fprintf(a.Out, "%s: %s (%s) → usable\n", got.Role, got.Path, state)
					continue
				}
				bad++
				fmt.Fprintf(a.Out, "%s: %s (%s) → not usable\n", got.Role, got.Path, state)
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
				return fmt.Errorf("%d role(s) have unusable config (details above)", bad)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&role, "role", "", "check only one machine: hub|agent")
	return cmd
}

// checkRole 加载并校验一个角色。
func (a *App) checkRole(role string) roleCheck {
	switch role {
	case "hub":
		l, err := rolecfg.LoadHub(rolecfg.Options{})
		err = errors.Join(err, l.Config.Notify.CheckFiles())
		return roleCheck{Role: "hub", Path: l.Path, Exists: l.Exists, Err: err}
	case "agent":
		l, err := rolecfg.LoadAgent(rolecfg.Options{})
		return roleCheck{Role: "agent", Path: l.Path, Exists: l.Exists, Err: err}
	default:
		// roleNames 是唯一入口，上面的编译期断言保证两者同步；走到这里说明断言被绕过了。
		panic(errors.New("checkRole does not recognise role " + role))
	}
}

// 编译期断言：checkRole 覆盖了 roleNames 里的每一个角色。
var _ = func() bool {
	for _, r := range roleNames {
		switch r {
		case "hub", "agent":
		default:
			panic(errors.New("roleNames and checkRole are out of sync: " + r))
		}
	}
	return true
}()
