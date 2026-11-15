package lifecycle

import (
	"context"
	"testing"

	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// TestLocalHubEnsureTokenWithNilLog 钉住真机上崩过的那条路。
//
// 现场：`agent install --from-file` 的清单里含执行机自己时，走的是**进程内 hub** 签发入网凭据
// （LocalHub.EnsureToken），而那条 CLI 路径没有建日志器——`LocalHub.Log` 是 nil 的 `*slog.Logger`。
// 带类型的 nil 装进接口后不等于 nil，`hub.New` 里 `opts.Log == nil` 判不出来，签发成功时
// 那一行 `s.log.Info` 直接 SIGSEGV（真机退出码 2 + 满屏栈）。
//
// 这条路径此前**没有任何测试**（lifecycle 的用例都用 fakeHub），所以坑一直躺在那儿。
// 这里用真配置、真 CA、真预登记名单走一遍，只要求：不崩，且拿得到凭据。
func TestLocalHubEnsureTokenWithNilLog(t *testing.T) {
	fx := newInitFixture(t)
	if _, err := HubInit(context.Background(), fx.options(writeKubeconfig(t, newFakeAPI(t)))); err != nil {
		t.Fatalf("hub init 应当成功: %v", err)
	}

	// 预登记一台机器：EnsureToken 的前提是"在名单里"（不在名单里会走不到写日志那一步）。
	const machineID = "0123456789abcdef0123456789abcdef"
	loaded, err := rolecfg.LoadHub(rolecfg.Options{})
	if err != nil {
		t.Fatalf("读 hub 配置失败: %v", err)
	}
	loaded.Config.Identity.Enrolled = append(loaded.Config.Identity.Enrolled,
		rolecfg.Node{MachineID: machineID, Name: "self-node"})
	if err := loaded.Config.Validate(); err != nil {
		t.Fatalf("补登记后的配置应当合法: %v", err)
	}
	if err := loaded.Config.Save(loaded.Path); err != nil {
		t.Fatalf("写回配置失败: %v", err)
	}

	// Log 故意留 nil：这正是崩溃的现场条件。
	tok, err := LocalHub{}.EnsureToken(machineID)
	if err != nil {
		t.Fatalf("签发凭据应当成功（带类型的 nil 日志器不该让它崩）: %v", err)
	}
	if len(tok) == 0 {
		t.Fatal("应当拿到凭据内容")
	}

	// 幂等：第二次拿的是同一枚（沿用，不重签）。
	again, err := LocalHub{}.EnsureToken(machineID)
	if err != nil {
		t.Fatalf("重复取凭据应当成功: %v", err)
	}
	if string(again) != string(tok) {
		t.Error("已存在的凭据应当沿用，不该重签")
	}
}
