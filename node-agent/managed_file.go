package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// Agent 以 root 身份维护的文件（authorized_keys、SSH 登录提醒及其登录脚本）共用的写入方式：
// 基于已打开的目录描述符操作，不跟随符号链接，先写临时文件再原子替换。

// managedTempInfix 出现在所有临时文件名里，用于识别中途退出时留下的文件。
const managedTempInfix = ".gpuops-"

// isSymlinkOpenError：带 O_NOFOLLOW 打开符号链接得到 ELOOP；同时带 O_DIRECTORY 时为 ENOTDIR。
func isSymlinkOpenError(err error) bool {
	return errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)
}

// replaceFileAt 把内容写入同目录的临时文件，设好属主与权限并落盘后原子替换 name。
func replaceFileAt(dir *os.File, name string, uid int, gid int, perm uint32, content []byte) (err error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmpName := "." + name + managedTempInfix + hex.EncodeToString(suffix[:])
	dirFD := int(dir.Fd())
	fd, err := unix.Openat(dirFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("创建临时文件失败：%w", err)
	}
	f := os.NewFile(uintptr(fd), tmpName)
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = unix.Unlinkat(dirFD, tmpName, 0)
		}
	}()
	if _, err := f.Write(content); err != nil {
		return fmt.Errorf("写入临时文件失败：%w", err)
	}
	if err := unix.Fchown(fd, uid, gid); err != nil {
		return fmt.Errorf("设置 %s 属主失败：%w", name, err)
	}
	if err := unix.Fchmod(fd, perm); err != nil {
		return fmt.Errorf("设置 %s 权限失败：%w", name, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("写入临时文件失败：%w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("写入临时文件失败：%w", err)
	}
	if err := unix.Renameat(dirFD, tmpName, dirFD, name); err != nil {
		return fmt.Errorf("替换 %s 失败：%w", name, err)
	}
	return nil
}

// ensureFileAt 让 name 的内容、属主与权限符合要求，返回是否有改动；已经符合时不重写。
func ensureFileAt(dir *os.File, name string, uid int, gid int, perm uint32, content []byte) (bool, error) {
	if fileMatchesAt(dir, name, uid, gid, perm, content) {
		return false, nil
	}
	return true, replaceFileAt(dir, name, uid, gid, perm, content)
}

func fileMatchesAt(dir *os.File, name string, uid int, gid int, perm uint32, content []byte) bool {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG ||
		int(st.Uid) != uid || int(st.Gid) != gid || st.Mode&0o7777 != perm || st.Size != int64(len(content)) {
		return false
	}
	// 文件可能归普通用户所有，读取期间还会变大：最多读到能判断不同为止。
	existing, err := io.ReadAll(io.LimitReader(f, int64(len(content))+1))
	return err == nil && bytes.Equal(existing, content)
}

// replaceManagedBlock 用 lines 替换 existing 里由 begin、end 两行标出的托管区块：已有区块时在原位置替换，
// 没有时追加到末尾，lines 为空时移除。标记不成对时返回错误：此时无法区分托管内容与用户自己的内容。
func replaceManagedBlock(existing []byte, begin string, end string, lines []string) ([]byte, error) {
	var kept bytes.Buffer
	insertAt, inBlock := -1, false
	for line := range bytes.Lines(existing) {
		switch string(bytes.TrimSpace(line)) {
		case begin:
			if inBlock {
				return nil, errors.New("BEGIN 重复出现")
			}
			inBlock = true
			if insertAt < 0 {
				insertAt = kept.Len()
			}
		case end:
			if !inBlock {
				return nil, errors.New("END 之前没有 BEGIN")
			}
			inBlock = false
		default:
			if !inBlock {
				kept.Write(line)
			}
		}
	}
	if inBlock {
		return nil, errors.New("BEGIN 之后没有 END")
	}
	rest := kept.Bytes()
	if len(lines) == 0 {
		return rest, nil
	}
	if insertAt < 0 {
		insertAt = len(rest)
	}
	var out bytes.Buffer
	out.Write(rest[:insertAt])
	if insertAt > 0 && rest[insertAt-1] != '\n' {
		out.WriteByte('\n')
	}
	out.WriteString(begin + "\n")
	for _, line := range lines {
		out.WriteString(line + "\n")
	}
	out.WriteString(end + "\n")
	out.Write(rest[insertAt:])
	return out.Bytes(), nil
}
