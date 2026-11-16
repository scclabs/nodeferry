package identity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 测试用的两个"32 位十六进制"取值。它们是随便挑的，只要求形态正确；
// 用例之间用两个不同的值来证明"取到的是哪一个来源"。
const (
	testMachineID  = "0123456789abcdef0123456789abcdef"
	testMachineID2 = "fedcba9876543210fedcba9876543210"
)

// TestCanonicalMachineID 覆盖规范化的所有分支：能通过的形态与必须拒绝的形态。
//
// 这里刻意同时放"大小写/连字符/空白"与"长度/字符集"两类：前者是同一个值的长相差异，
// 必须收敛到同一结果；后者是读错了文件，必须报错——两者混在一起处理才是这个函数的
// 全部意义（少任何一类，身份都会"看起来能用"）。
func TestCanonicalMachineID(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"小写 32 位原样通过", "0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef", false},
		{"大写转小写", "0123456789ABCDEF0123456789ABCDEF", "0123456789abcdef0123456789abcdef", false},
		{"UUID 形态去掉连字符", "01234567-89AB-CDEF-0123-456789ABCDEF", "0123456789abcdef0123456789abcdef", false},
		{"去掉末尾换行（/etc/machine-id 的真实长相）", "0123456789abcdef0123456789abcdef\n", "0123456789abcdef0123456789abcdef", false},
		{"去掉首尾与中间空白", " 01234567 89ab\tcdef 0123456789abcdef \n", "0123456789abcdef0123456789abcdef", false},
		{"空串报错", "", "", true},
		{"全空白报错", " \n\t ", "", true},
		{"31 位报错（复制被截断）", "0123456789abcdef0123456789abcde", "", true},
		{"33 位报错（多带了一个字符）", "0123456789abcdef0123456789abcdef0", "", true},
		{"非十六进制字符报错", "0123456789abcdef0123456789abcdeg", "", true},
		{"hostname 形状报错（读错了文件）", "gpu-b2", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CanonicalMachineID(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("CanonicalMachineID(%q) 应当报错，却返回 %q", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("CanonicalMachineID(%q) 应当通过，却报错: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("CanonicalMachineID(%q) = %q，期望 %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestCanonicalMachineIDIsIdempotent 证明"规范化过的值再规范化还是它自己"。
//
// 这条比看起来重要：ReadMachineID 的返回值会写进证书 SAN，也会与预登记名单里的值比较；
// 只要规范化不是幂等的，两处就会各自再算一次而得到不同结果。
func TestCanonicalMachineIDIsIdempotent(t *testing.T) {
	once, err := CanonicalMachineID("01234567-89AB-CDEF-0123-456789ABCDEF")
	if err != nil {
		t.Fatalf("首次规范化失败: %v", err)
	}
	twice, err := CanonicalMachineID(once)
	if err != nil {
		t.Fatalf("二次规范化失败: %v", err)
	}
	if once != twice {
		t.Fatalf("规范化不是幂等的：第一次 %q，第二次 %q", once, twice)
	}
}

// TestDefaultPaths 盯住契约 §2.1 的两个默认路径：写错一个字母就会在真机上读不到身份。
func TestDefaultPaths(t *testing.T) {
	p := DefaultPaths()
	if p.MachineIDFile != "/etc/machine-id" {
		t.Errorf("MachineIDFile = %q，期望 /etc/machine-id", p.MachineIDFile)
	}
	if p.ProductUUIDFile != "/sys/class/dmi/id/product_uuid" {
		t.Errorf("ProductUUIDFile = %q，期望 /sys/class/dmi/id/product_uuid", p.ProductUUIDFile)
	}
}

// TestReadMachineID 用 t.TempDir() 造文件覆盖优先级与回退。
//
// 为什么不碰真机的 /etc/machine-id：那会把测试结果绑在跑测试的这台机器上
// （CI 容器里它常常是空的），而且"回退"这一半根本触发不到。
func TestReadMachineID(t *testing.T) {
	t.Run("machine-id 与 product_uuid 都在时优先 machine-id", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, midPath, " 01234567-89AB-CDEF-0123-456789ABCDEF \n")
		writeTestFile(t, uuidPath, testMachineID2)

		got, err := Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("两个来源都可用时不应报错: %v", err)
		}
		if got != testMachineID {
			t.Fatalf("应取 machine-id 的规范化值 %q，实际 %q", testMachineID, got)
		}
	})

	t.Run("machine-id 缺失时回退 product_uuid", func(t *testing.T) {
		dir := t.TempDir()
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, uuidPath, testMachineID2)

		got, err := Paths{MachineIDFile: filepath.Join(dir, "不存在"), ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("machine-id 缺失时应回退而不是报错: %v", err)
		}
		if got != testMachineID2 {
			t.Fatalf("应回退到 product_uuid 的值 %q，实际 %q", testMachineID2, got)
		}
	})

	t.Run("machine-id 内容非法时回退 product_uuid", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, midPath, "gpu-b2\n") // 容器里常见：machine-id 被写成主机名
		writeTestFile(t, uuidPath, "FEDCBA98-7654-3210-FEDC-BA9876543210\n")

		got, err := Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("machine-id 非法时应回退而不是报错: %v", err)
		}
		if got != testMachineID2 {
			t.Fatalf("应回退到规范化后的 product_uuid %q，实际 %q", testMachineID2, got)
		}
	})

	t.Run("machine-id 是空文件时回退", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, midPath, "")
		writeTestFile(t, uuidPath, testMachineID)

		got, err := Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("空 machine-id 时应回退: %v", err)
		}
		if got != testMachineID {
			t.Fatalf("应回退到 product_uuid %q，实际 %q", testMachineID, got)
		}
	})

	t.Run("未配置的路径被跳过而不是当默认路径读", func(t *testing.T) {
		dir := t.TempDir()
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, uuidPath, testMachineID2)

		got, err := Paths{MachineIDFile: "", ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("MachineIDFile 未配置时应跳过并读 product_uuid: %v", err)
		}
		if got != testMachineID2 {
			t.Fatalf("应读到 %q，实际 %q", testMachineID2, got)
		}
	})

	t.Run("两个来源都拿不到时报错且指出两个路径", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")

		_, err := Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}.ReadMachineID()
		if err == nil {
			t.Fatal("两个来源都缺失时必须报错（契约：绝不生成随机值）")
		}
		msg := err.Error()
		for _, want := range []string{midPath, uuidPath, "refuse to start"} {
			if !strings.Contains(msg, want) {
				t.Errorf("错误信息里应包含 %q，便于照着排查；实际: %s", want, msg)
			}
		}
	})

	t.Run("两个来源都非法时报错", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, midPath, "not-a-machine-id")
		writeTestFile(t, uuidPath, "also-not-a-uuid")

		if _, err := (Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}).ReadMachineID(); err == nil {
			t.Fatal("两个来源都非法时必须报错")
		}
	})

	t.Run("两个路径都未配置时报错", func(t *testing.T) {
		if _, err := (Paths{}).ReadMachineID(); err == nil {
			t.Fatal("Paths 全空时必须报错（不能悄悄去读真机的 /etc/machine-id）")
		}
	})
}

// writeTestFile 是造测试文件的唯一入口：权限固定 0600，避免测试文件本身被 umask 影响。
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("造测试文件 %s 失败: %v", path, err)
	}
}
