package version

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	cases := []struct {
		in      string
		want    Semver
		wantErr string // 非空表示必须报错，且错误信息要包含这段文字
	}{
		{in: "0.6.1", want: Semver{Major: 0, Minor: 6, Patch: 1}},
		{in: " 1.2.3 ", want: Semver{Major: 1, Minor: 2, Patch: 3}},
		{in: "10.0.0", want: Semver{Major: 10}},
		{in: "0.0.0-dev", want: Semver{Pre: "dev"}},
		{in: "1.0.0-rc.1", want: Semver{Major: 1, Pre: "rc.1"}},
		{in: "1.0.0+build.7", want: Semver{Major: 1, Meta: "build.7"}},
		{in: "1.0.0-rc.1+build.7", want: Semver{Major: 1, Pre: "rc.1", Meta: "build.7"}},

		{in: "", wantErr: "版本号为空"},
		{in: "v0.6.1", wantErr: "v 前缀"},
		{in: "V1.0.0", wantErr: "v 前缀"},
		{in: "1.2", wantErr: "不是三段"},
		{in: "1.2.3.4", wantErr: "不是三段"},
		{in: "1.2.x", wantErr: "只能是十进制数字"},
		{in: "1.2.", wantErr: "为空"},
		{in: "01.2.3", wantErr: "前导零"},
		{in: "1.0.0-", wantErr: "预发布标识为空"},
		{in: "1.0.0-rc..1", wantErr: "空的标识符"},
		{in: "1.0.0-rc 1", wantErr: "非法字符"},
		{in: "1.0.0+", wantErr: "构建元数据为空"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := Parse(tc.in)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("Parse(%q) 应当报错（期望提示里含 %q），实际通过并得到 %+v", tc.in, tc.wantErr, got)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("Parse(%q) 的错误信息没说到点子上：%v（期望含 %q）", tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q) 失败: %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("Parse(%q) = %+v，期望 %+v", tc.in, got, tc.want)
			}
			// 往返：String 出来的东西必须还能解析回同一个值（日志与报告里出现的就是它）。
			again, err := Parse(got.String())
			if err != nil {
				t.Fatalf("Parse(%q.String()) 失败: %v", tc.in, err)
			}
			if again != got {
				t.Errorf("往返不一致：%+v → %q → %+v", got, got.String(), again)
			}
		})
	}
}

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.6.1", "0.6.1", 0},
		{"0.6.0", "0.6.1", -1},
		{"0.7.0", "0.6.9", 1},
		{"1.0.0", "0.99.99", 1},
		// 本地构建产物 0.0.0-dev 比任何正式版都旧——这是"开发版不该被当成正式版"的依据。
		{"0.0.0-dev", "0.0.1", -1},
		{"0.0.0-dev", "0.0.0", -1},
		// 预发布标识：1.0.0-rc.1 < 1.0.0-rc.2 < 1.0.0
		{"1.0.0-rc.1", "1.0.0-rc.2", -1},
		{"1.0.0-rc.2", "1.0.0", -1},
		{"1.0.0-rc.2", "1.0.0-rc.10", -1}, // 数字段按数值比，不是字符串
		{"1.0.0-alpha", "1.0.0-1", 1},     // 字母标识符 > 数字标识符
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		// 构建元数据不参与比较
		{"1.0.0+aaa", "1.0.0+bbb", 0},
		{"1.0.0+aaa", "1.0.0", 0},
	}
	for _, tc := range cases {
		t.Run(tc.a+"_"+tc.b, func(t *testing.T) {
			got, err := Compare(tc.a, tc.b)
			if err != nil {
				t.Fatalf("Compare(%q, %q) 失败: %v", tc.a, tc.b, err)
			}
			if got != tc.want {
				t.Errorf("Compare(%q, %q) = %d，期望 %d", tc.a, tc.b, got, tc.want)
			}
			// 反对称：反过来必须是相反数。
			if back, err := Compare(tc.b, tc.a); err != nil || back != -tc.want {
				t.Errorf("Compare(%q, %q) = %d（err=%v），期望 %d", tc.b, tc.a, back, err, -tc.want)
			}
		})
	}

	if _, err := Compare("1.2.3", "x"); err == nil {
		t.Error("任一侧不是版本号时应当报错，而不是当成相等或更小")
	}
}

func TestAtLeast(t *testing.T) {
	cases := []struct {
		v, min string
		want   bool
	}{
		{"0.6.1", "0.6.1", true},
		{"0.6.2", "0.6.1", true},
		{"0.6.0", "0.6.1", false},
		{"1.0.0", "0.99.0", true},
		{"0.0.0-dev", "0.0.1", false},
	}
	for _, tc := range cases {
		got, err := AtLeast(tc.v, tc.min)
		if err != nil {
			t.Fatalf("AtLeast(%q, %q) 失败: %v", tc.v, tc.min, err)
		}
		if got != tc.want {
			t.Errorf("AtLeast(%q, %q) = %v，期望 %v", tc.v, tc.min, got, tc.want)
		}
	}
	if _, err := AtLeast("0.6.1", "v0.6.0"); err == nil {
		t.Error("最低支持版本写错时必须报错：把 v 前缀混进来会得到错误的放行结论")
	}
}

func TestString(t *testing.T) {
	// 只断言"能看到三个注入值"，不锁死排版：排版属于 CLI 的展示细节。
	s := String()
	for _, want := range []string{Version, Commit, Date} {
		if !strings.Contains(s, want) {
			t.Errorf("版本描述 %q 里应当出现 %q", s, want)
		}
	}
}

func TestProtocol(t *testing.T) {
	// 协议版本必须是 major.minor（不带 patch），且 major 与 proto 包名 nodeferry.v1 对应。
	v := CurrentProtocol()
	if v.Major != 1 {
		t.Errorf("协议版本 major = %d，期望 1（proto 包是 nodeferry.v1；提升 major 意味着拒绝旧端连接，必须同步契约）", v.Major)
	}
	if got := v.String(); got != Protocol {
		t.Errorf("CurrentProtocol().String() = %q，期望与常量一致（%q）", got, Protocol)
	}

	cases := []struct {
		peer string
		want bool
		bad  bool
	}{
		{peer: Protocol, want: true},
		{peer: "1.7", want: true}, // 同一 major 内的 minor 变化：放行
		{peer: "2.0", want: false},
		{peer: "0.9", want: false},
		{peer: "1", bad: true},     // 缺 minor
		{peer: "1.0.2", bad: true}, // 协议版本不带 patch
		{peer: "", bad: true},
	}
	for _, tc := range cases {
		t.Run(tc.peer, func(t *testing.T) {
			got, err := CompatibleWithCurrent(tc.peer)
			if tc.bad {
				if err == nil {
					t.Fatalf("对端协议版本 %q 非法时应当报错，实际得到 %v", tc.peer, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("CompatibleWithCurrent(%q) 失败: %v", tc.peer, err)
			}
			if got != tc.want {
				t.Errorf("CompatibleWithCurrent(%q) = %v，期望 %v", tc.peer, got, tc.want)
			}
		})
	}
}
