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

		{in: "", wantErr: "version is empty"},
		{in: "v0.6.1", wantErr: "v prefix"},
		{in: "V1.0.0", wantErr: "v prefix"},
		{in: "1.2", wantErr: "is not three parts"},
		{in: "1.2.3.4", wantErr: "is not three parts"},
		{in: "1.2.x", wantErr: "must be decimal digits only"},
		{in: "1.2.", wantErr: "is empty"},
		{in: "01.2.3", wantErr: "leading zeros"},
		{in: "1.0.0-", wantErr: "pre-release identifier is empty"},
		{in: "1.0.0-rc..1", wantErr: "empty identifier"},
		{in: "1.0.0-rc 1", wantErr: "illegal character"},
		{in: "1.0.0+", wantErr: "build metadata is empty"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := Parse(tc.in)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("Parse(%q) should fail (expected message to contain %q), but it passed with %+v", tc.in, tc.wantErr, got)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("Parse(%q)  error message is off target: %v (expected to contain %q)", tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q) failed: %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("Parse(%q) = %+v, want %+v", tc.in, got, tc.want)
			}
			// 往返：String 出来的东西必须还能解析回同一个值（日志与报告里出现的就是它）。
			again, err := Parse(got.String())
			if err != nil {
				t.Fatalf("Parse(%q.String()) failed: %v", tc.in, err)
			}
			if again != got {
				t.Errorf("round trip mismatch: %+v → %q → %+v", got, got.String(), again)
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
				t.Fatalf("Compare(%q, %q) failed: %v", tc.a, tc.b, err)
			}
			if got != tc.want {
				t.Errorf("Compare(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
			}
			// 反对称：反过来必须是相反数。
			if back, err := Compare(tc.b, tc.a); err != nil || back != -tc.want {
				t.Errorf("Compare(%q, %q) = %d (err=%v), want %d", tc.b, tc.a, back, err, -tc.want)
			}
		})
	}

	if _, err := Compare("1.2.3", "x"); err == nil {
		t.Error("an error must be returned when either side is not a version, not treated as equal or smaller")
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
			t.Fatalf("AtLeast(%q, %q) failed: %v", tc.v, tc.min, err)
		}
		if got != tc.want {
			t.Errorf("AtLeast(%q, %q) = %v, want %v", tc.v, tc.min, got, tc.want)
		}
	}
	if _, err := AtLeast("0.6.1", "v0.6.0"); err == nil {
		t.Error("an invalid minimum supported version must be an error: letting a v prefix through would yield a wrong pass verdict")
	}
}

func TestString(t *testing.T) {
	// 只断言"能看到三个注入值"，不锁死排版：排版属于 CLI 的展示细节。
	s := String()
	for _, want := range []string{Version, Commit, Date} {
		if !strings.Contains(s, want) {
			t.Errorf("version description %q should contain %q", s, want)
		}
	}
}

func TestProtocol(t *testing.T) {
	// 协议版本必须是 major.minor（不带 patch），且 major 与 proto 包名 nodeferry.v1 对应。
	v := CurrentProtocol()
	if v.Major != 1 {
		t.Errorf("protocol version major = %d, want 1 (the proto package is nodeferry.v1; raising major means rejecting old peers and the contract must be updated in sync)", v.Major)
	}
	if got := v.String(); got != Protocol {
		t.Errorf("CurrentProtocol().String() = %q, want it to match the constant (%q)", got, Protocol)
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
					t.Fatalf("an invalid peer protocol version %q should error, got %v", tc.peer, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("CompatibleWithCurrent(%q) failed: %v", tc.peer, err)
			}
			if got != tc.want {
				t.Errorf("CompatibleWithCurrent(%q) = %v, want %v", tc.peer, got, tc.want)
			}
		})
	}
}
