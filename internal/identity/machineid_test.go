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
		{"32 lowercase chars pass unchanged", "0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef", false},
		{"uppercase to lowercase", "0123456789ABCDEF0123456789ABCDEF", "0123456789abcdef0123456789abcdef", false},
		{"UUID form with hyphens removed", "01234567-89AB-CDEF-0123-456789ABCDEF", "0123456789abcdef0123456789abcdef", false},
		{"trailing newline stripped (real /etc/machine-id form)", "0123456789abcdef0123456789abcdef\n", "0123456789abcdef0123456789abcdef", false},
		{"leading, trailing and inner whitespace stripped", " 01234567 89ab\tcdef 0123456789abcdef \n", "0123456789abcdef0123456789abcdef", false},
		{"empty string: error", "", "", true},
		{"all-whitespace: error", " \n\t ", "", true},
		{"31 chars rejected (truncated copy)", "0123456789abcdef0123456789abcde", "", true},
		{"33 chars rejected (one extra char)", "0123456789abcdef0123456789abcdef0", "", true},
		{"non-hex char: error", "0123456789abcdef0123456789abcdeg", "", true},
		{"hostname-shaped value rejected (wrong file read)", "gpu-b2", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CanonicalMachineID(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("CanonicalMachineID(%q) should fail, but returned %q", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("CanonicalMachineID(%q) should pass, but failed: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("CanonicalMachineID(%q) = %q, want %q", tc.in, got, tc.want)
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
		t.Fatalf("first normalization failed: %v", err)
	}
	twice, err := CanonicalMachineID(once)
	if err != nil {
		t.Fatalf("second normalization failed: %v", err)
	}
	if once != twice {
		t.Fatalf("normalization is not idempotent: first %q, second %q", once, twice)
	}
}

// TestDefaultPaths 盯住契约 §2.1 的两个默认路径：写错一个字母就会在真机上读不到身份。
func TestDefaultPaths(t *testing.T) {
	p := DefaultPaths()
	if p.MachineIDFile != "/etc/machine-id" {
		t.Errorf("MachineIDFile = %q, want /etc/machine-id", p.MachineIDFile)
	}
	if p.ProductUUIDFile != "/sys/class/dmi/id/product_uuid" {
		t.Errorf("ProductUUIDFile = %q, want /sys/class/dmi/id/product_uuid", p.ProductUUIDFile)
	}
}

// TestReadMachineID 用 t.TempDir() 造文件覆盖优先级与回退。
//
// 为什么不碰真机的 /etc/machine-id：那会把测试结果绑在跑测试的这台机器上
// （CI 容器里它常常是空的），而且"回退"这一半根本触发不到。
func TestReadMachineID(t *testing.T) {
	t.Run("machine-id preferred when both machine-id and product_uuid exist", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, midPath, " 01234567-89AB-CDEF-0123-456789ABCDEF \n")
		writeTestFile(t, uuidPath, testMachineID2)

		got, err := Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("no error when both sources are available: %v", err)
		}
		if got != testMachineID {
			t.Fatalf("should take the normalized machine-id %q, got %q", testMachineID, got)
		}
	})

	t.Run("fall back to product_uuid when machine-id is missing", func(t *testing.T) {
		dir := t.TempDir()
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, uuidPath, testMachineID2)

		got, err := Paths{MachineIDFile: filepath.Join(dir, "missing"), ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("missing machine-id should fall back, not error: %v", err)
		}
		if got != testMachineID2 {
			t.Fatalf("should fall back to the product_uuid value %q, got %q", testMachineID2, got)
		}
	})

	t.Run("fall back to product_uuid when machine-id content is invalid", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, midPath, "gpu-b2\n") // common in containers: machine-id written as the hostname
		writeTestFile(t, uuidPath, "FEDCBA98-7654-3210-FEDC-BA9876543210\n")

		got, err := Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("invalid machine-id should fall back, not error: %v", err)
		}
		if got != testMachineID2 {
			t.Fatalf("should fall back to the normalized product_uuid %q, got %q", testMachineID2, got)
		}
	})

	t.Run("fall back when machine-id is an empty file", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, midPath, "")
		writeTestFile(t, uuidPath, testMachineID)

		got, err := Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("empty machine-id should fall back: %v", err)
		}
		if got != testMachineID {
			t.Fatalf("should fall back to product_uuid %q, got %q", testMachineID, got)
		}
	})

	t.Run("unset paths are skipped instead of read as defaults", func(t *testing.T) {
		dir := t.TempDir()
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, uuidPath, testMachineID2)

		got, err := Paths{MachineIDFile: "", ProductUUIDFile: uuidPath}.ReadMachineID()
		if err != nil {
			t.Fatalf("when MachineIDFile is unset, should skip and read product_uuid: %v", err)
		}
		if got != testMachineID2 {
			t.Fatalf("should read %q, got %q", testMachineID2, got)
		}
	})

	t.Run("error when both sources are unavailable, naming both paths", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")

		_, err := Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}.ReadMachineID()
		if err == nil {
			t.Fatal("both sources missing must error (contract: never generate a random value)")
		}
		msg := err.Error()
		for _, want := range []string{midPath, uuidPath, "refuse to start"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error should contain %q for troubleshooting; got: %s", want, msg)
			}
		}
	})

	t.Run("both sources invalid: error", func(t *testing.T) {
		dir := t.TempDir()
		midPath := filepath.Join(dir, "machine-id")
		uuidPath := filepath.Join(dir, "product_uuid")
		writeTestFile(t, midPath, "not-a-machine-id")
		writeTestFile(t, uuidPath, "also-not-a-uuid")

		if _, err := (Paths{MachineIDFile: midPath, ProductUUIDFile: uuidPath}).ReadMachineID(); err == nil {
			t.Fatal("both sources invalid must error")
		}
	})

	t.Run("error when both paths are unset", func(t *testing.T) {
		if _, err := (Paths{}).ReadMachineID(); err == nil {
			t.Fatal("all Paths empty must error (must not silently read the real /etc/machine-id)")
		}
	})
}

// writeTestFile 是造测试文件的唯一入口：权限固定 0600，避免测试文件本身被 umask 影响。
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("creating test file %s failed: %v", path, err)
	}
}
