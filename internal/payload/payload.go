// Package payload 管"把执行机上正在运行的这一份二进制装到目标位置"：sha256 比对、旧版备份、
// 原子替换。
//
// 谁用它：`hub init` 装自己（执行机），`agent install` / `agent upgrade` 经 SSH 推给节点
// （设计稿 §6.3）。推的**永远是执行机上正在运行的那一份**（`os.Executable`），因此两侧
// 同源同版本不是靠约定，而是靠"没有第二份可推的二进制"。
package payload

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	// Mode 是二进制的权限。
	Mode os.FileMode = 0o755
	// BackupSuffix 是旧二进制的备份后缀：升级不回滚，
	// 但回滚点必须留在能被找到的地方。
	BackupSuffix = ".bak"
)

// Fingerprint 返回文件内容的 sha256（小写 hex）。
//
// 它是"这一份是不是同一份"的唯一判据：版本号可以相同而二进制不同（本地构建），
// 时间戳更是什么都说明不了。
func Fingerprint(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("read %s to compute sha256: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Install 把 exe 装到 dest，返回本次是否真的改动。
//
// changed=false 是幂等的判据：内容一致就回"已是最新（未改动）"，一个字节都不写——
// 幂等不是"重跑不报错"，而是"重跑不产生任何副作用"（不换 inode、不重启服务）。
//
// 内容不同时：旧文件先备份成 dest+".bak"，再原子替换（同目录临时文件 + rename）。
// 用 rename 而不是"就地覆盖"的原因是正在运行的进程可能还开着那个 inode：就地截断会让
// 运行中的服务读到半个二进制（真机上表现为随机 SIGBUS/段错误）。
func Install(exe, dest string) (changed bool, err error) {
	if exe == "" {
		return false, errors.New("no source binary to install (exe is empty)")
	}
	if dest == "" {
		return false, errors.New("no install target path (dest is empty)")
	}
	srcFP, err := Fingerprint(exe)
	if err != nil {
		return false, fmt.Errorf("failed to compute sha256 of source binary: %w", err)
	}
	if dstFP, err := Fingerprint(dest); err == nil && dstFP == srcFP {
		return false, nil
	} else if err != nil && !os.IsNotExist(err) {
		// 目标存在但读不出来（权限、目录误配）：让下面的写入步骤去报那个错，
		// 那里的错误信息带着路径与权限上下文。
		_ = err
	}

	if dir := filepath.Dir(dest); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return false, fmt.Errorf("create binary directory %s: %w", dir, err)
		}
	}

	src, err := os.Open(exe)
	if err != nil {
		return false, fmt.Errorf("open source binary %s: %w", exe, err)
	}
	defer func() { _ = src.Close() }()

	// 随机名 + CreateTemp（O_EXCL，创建即 0600）：不跟随预置的符号链接，也不继承旧文件的属主。
	out, err := os.CreateTemp(filepath.Dir(dest), ".nodeferry-*.tmp")
	if err != nil {
		return false, fmt.Errorf("create temp file next to %s: %w", dest, err)
	}
	tmp := out.Name()
	// 成功 rename 之后 tmp 已不存在，这个 Remove 只在失败路径上真正生效。
	defer func() { _ = os.Remove(tmp) }()
	_, copyErr := io.Copy(out, src)
	if err := errors.Join(copyErr, out.Sync(), out.Chmod(Mode), out.Close()); err != nil {
		return false, fmt.Errorf("write temp copy %s: %w", tmp, err)
	}
	// rename 前复核：临时文件必须仍与源内容一致，否则拒绝替换目标。
	if got, err := Fingerprint(tmp); err != nil || got != srcFP {
		return false, fmt.Errorf("temp copy %s does not match source sha256 %s (re-read: %v)", tmp, srcFP, err)
	}

	if _, err := os.Stat(dest); err == nil {
		backup := dest + BackupSuffix
		// 先删旧备份再改名：rename 到已存在的文件在 Windows 上会失败，
		// 而"备份没成功就不动目标"这条保持不动。
		if err := os.Remove(backup); err != nil && !os.IsNotExist(err) {
			return false, fmt.Errorf("clean up old backup %s: %w", backup, err)
		}
		if err := os.Rename(dest, backup); err != nil {
			return false, fmt.Errorf("back up existing binary %s → %s: %w", dest, backup, err)
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		return false, fmt.Errorf("atomically replace %s: %w", dest, err)
	}
	return true, nil
}

// Same 报告两个文件内容是否一致（读不到就是不一致——"读不到"不能当成"一样"）。
func Same(a, b string) bool {
	fa, err := Fingerprint(a)
	if err != nil {
		return false
	}
	fb, err := Fingerprint(b)
	if err != nil {
		return false
	}
	return fa == fb
}
