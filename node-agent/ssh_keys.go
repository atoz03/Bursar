package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// sync_ssh_keys：把用户在平台上登记的 SSH 公钥写入本地账号的 ~/.ssh/authorized_keys。
// 只改写 BEGIN / END 标记之间的托管区块，其余行（用户自己添加的公钥、注释、选项）原样保留。
//
// Agent 以 root 运行，而家目录归用户所有，用户可以随时替换其中的文件。因此全程基于目录文件描述符操作
// （openat + O_NOFOLLOW），不按路径二次打开：家目录必须属于该账号，.ssh 或 authorized_keys 是符号链接时直接拒绝，
// 不会被诱导去读写 /root 等其他位置的文件。新内容写到同目录的临时文件后 rename，读者不会看到写了一半的文件。

const (
	managedKeysBegin = "# BEGIN GPU-OPS MANAGED KEYS"
	managedKeysEnd   = "# END GPU-OPS MANAGED KEYS"

	maxManagedSSHKeys      = 64
	maxAuthorizedKeysBytes = 1 << 20

	sshDirName         = ".ssh"
	authorizedKeysName = "authorized_keys"
)

// managedSSHKeyTypes 与控制器允许登记的公钥类型一致（RSA 位数由控制器校验）。
var managedSSHKeyTypes = map[string]bool{
	"ssh-ed25519":                        true,
	"ecdsa-sha2-nistp256":                true,
	"ecdsa-sha2-nistp384":                true,
	"ecdsa-sha2-nistp521":                true,
	"sk-ssh-ed25519@openssh.com":         true,
	"sk-ecdsa-sha2-nistp256@openssh.com": true,
	"ssh-rsa":                            true,
}

// normalizeManagedSSHKeys 逐行校验控制器下发的公钥：必须恰好是“类型 base64”，不接受选项、注释、换行或控制字符，
// 并且 base64 内嵌的类型与行首一致。重复的公钥只保留一份。
func normalizeManagedSSHKeys(keys []string) ([]string, error) {
	if keys == nil {
		return nil, errors.New("动作缺少 ssh_public_keys")
	}
	if len(keys) > maxManagedSSHKeys {
		return nil, fmt.Errorf("托管公钥过多：%d（上限 %d）", len(keys), maxManagedSSHKeys)
	}
	out := make([]string, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for i, key := range keys {
		keyType, encoded, ok := strings.Cut(key, " ")
		if !ok || !managedSSHKeyTypes[keyType] {
			return nil, fmt.Errorf("第 %d 个公钥的类型不受支持或带有选项", i+1)
		}
		// StdEncoding 会跳过换行，必须先排除；空格、制表符与其他字符由严格解码拒绝。
		if strings.ContainsAny(encoded, "\r\n") {
			return nil, fmt.Errorf("第 %d 个公钥包含换行", i+1)
		}
		blob, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || len(blob) < 4 {
			return nil, fmt.Errorf("第 %d 个公钥不是合法的 base64", i+1)
		}
		n := uint64(binary.BigEndian.Uint32(blob))
		if n > uint64(len(blob)-4) || string(blob[4:4+n]) != keyType {
			return nil, fmt.Errorf("第 %d 个公钥的内容与类型不一致", i+1)
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out, nil
}

// replaceManagedKeyBlock 用 keys 替换 existing 里的托管区块：已有区块时在原位置替换，没有时追加到末尾，
// keys 为空时移除。标记不成对时返回错误：此时无法区分托管公钥与用户自己的公钥，猜测可能误删用户的公钥，
// 或让已在平台上删除的公钥继续生效。
func replaceManagedKeyBlock(existing []byte, keys []string) ([]byte, error) {
	var kept bytes.Buffer
	insertAt, inBlock := -1, false
	for line := range bytes.Lines(existing) {
		switch string(bytes.TrimSpace(line)) {
		case managedKeysBegin:
			if inBlock {
				return nil, errors.New("authorized_keys 的托管标记不完整：BEGIN 重复出现")
			}
			inBlock = true
			if insertAt < 0 {
				insertAt = kept.Len()
			}
		case managedKeysEnd:
			if !inBlock {
				return nil, errors.New("authorized_keys 的托管标记不完整：END 之前没有 BEGIN")
			}
			inBlock = false
		default:
			if !inBlock {
				kept.Write(line)
			}
		}
	}
	if inBlock {
		return nil, errors.New("authorized_keys 的托管标记不完整：BEGIN 之后没有 END")
	}
	rest := kept.Bytes()
	if len(keys) == 0 {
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
	out.WriteString(managedKeysBegin + "\n")
	for _, key := range keys {
		out.WriteString(key + "\n")
	}
	out.WriteString(managedKeysEnd + "\n")
	out.Write(rest[insertAt:])
	return out.Bytes(), nil
}

// isSymlinkOpenError：带 O_NOFOLLOW 打开符号链接得到 ELOOP；同时带 O_DIRECTORY 时为 ENOTDIR。
func isSymlinkOpenError(err error) bool {
	return errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)
}

// openManagedSSHDir 打开家目录下的 .ssh（必须是真实目录，且属于该账号或 root）。不存在时：create 为 true 则
// 以 0700 创建并交给该账号，否则返回 nil。
func openManagedSSHDir(home *os.File, uid int, gid int, create bool) (*os.File, error) {
	open := func() (int, error) {
		return unix.Openat(int(home.Fd()), sshDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	fd, err := open()
	created := false
	if errors.Is(err, unix.ENOENT) {
		if !create {
			return nil, nil
		}
		if err := unix.Mkdirat(int(home.Fd()), sshDirName, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, fmt.Errorf("创建 .ssh 目录失败：%w", err)
		} else if err == nil {
			created = true
		}
		fd, err = open()
	}
	if isSymlinkOpenError(err) {
		return nil, errors.New(".ssh 是符号链接或不是目录，已拒绝写入")
	}
	if err != nil {
		return nil, fmt.Errorf("打开 .ssh 目录失败：%w", err)
	}
	dir := os.NewFile(uintptr(fd), sshDirName)
	if err := prepareManagedSSHDir(dir, uid, gid, created); err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

func prepareManagedSSHDir(dir *os.File, uid int, gid int, created bool) error {
	fd := int(dir.Fd())
	if created {
		// 创建与打开之间目录可能被换成别的目录：刚创建的目录一定是空的，不为空时不能把它交给该账号。
		if names, err := dir.Readdirnames(1); len(names) > 0 || (err != nil && !errors.Is(err, io.EOF)) {
			return errors.New(".ssh 目录在创建过程中被替换，已拒绝写入")
		}
		if err := unix.Fchown(fd, uid, gid); err != nil {
			return fmt.Errorf("设置 .ssh 目录属主失败：%w", err)
		}
		// mkdir 的权限受 umask 影响，显式设为 0700。
		if err := unix.Fchmod(fd, 0o700); err != nil {
			return fmt.Errorf("设置 .ssh 目录权限失败：%w", err)
		}
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("读取 .ssh 目录信息失败：%w", err)
	}
	if int(st.Uid) != uid && st.Uid != 0 {
		return fmt.Errorf(".ssh 目录不属于该账号（uid=%d），已拒绝写入", st.Uid)
	}
	// 组或其他用户可写时 sshd（StrictModes）会忽略 authorized_keys，公钥不会生效。
	if perm := st.Mode & 0o777; perm&0o022 != 0 {
		if err := unix.Fchmod(fd, perm&^0o022); err != nil {
			return fmt.Errorf("收紧 .ssh 目录权限失败：%w", err)
		}
	}
	return nil
}

// checkAuthorizedKeysStat 判断能否读取并改写这个 authorized_keys。改写后的文件归该账号所有，因此原文件必须是该账号
// 本来就能读到的普通文件：有其他硬链接时可能链接到他人的文件；属于 root 且该账号读不到时，可能是别处的 root 专用
// 文件被移动到了这里（sshd 以该账号的身份读取 authorized_keys，这样的文件本来也不会生效）。
func checkAuthorizedKeysStat(st unix.Stat_t, uid int, gid int) error {
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return errors.New("authorized_keys 不是普通文件，已拒绝写入")
	case int(st.Uid) != uid && st.Uid != 0:
		return fmt.Errorf("authorized_keys 不属于该账号（uid=%d），已拒绝写入", st.Uid)
	case int(st.Uid) != uid && st.Mode&0o004 == 0 && (int(st.Gid) != gid || st.Mode&0o040 == 0):
		return errors.New("authorized_keys 属于 root 且该账号不可读，已拒绝写入")
	case st.Nlink != 1:
		return errors.New("authorized_keys 存在其他硬链接，已拒绝写入")
	}
	return nil
}

// readAuthorizedKeysAt 读取 .ssh 目录里的 authorized_keys；不存在时 found=false。
func readAuthorizedKeysAt(dir *os.File, uid int, gid int) (content []byte, perm uint32, found bool, err error) {
	fd, err := unix.Openat(int(dir.Fd()), authorizedKeysName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, 0, false, nil
	case isSymlinkOpenError(err):
		return nil, 0, false, errors.New("authorized_keys 是符号链接，已拒绝写入")
	case err != nil:
		return nil, 0, false, fmt.Errorf("打开 authorized_keys 失败：%w", err)
	}
	f := os.NewFile(uintptr(fd), authorizedKeysName)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, 0, false, fmt.Errorf("读取 authorized_keys 信息失败：%w", err)
	}
	if err := checkAuthorizedKeysStat(st, uid, gid); err != nil {
		return nil, 0, false, err
	}
	content, err = io.ReadAll(io.LimitReader(f, maxAuthorizedKeysBytes+1))
	if err != nil {
		return nil, 0, false, fmt.Errorf("读取 authorized_keys 失败：%w", err)
	}
	if len(content) > maxAuthorizedKeysBytes {
		return nil, 0, false, fmt.Errorf("authorized_keys 超过 %d KiB，已拒绝写入", maxAuthorizedKeysBytes>>10)
	}
	return content, st.Mode & 0o777, true, nil
}

// replaceAuthorizedKeysAt 把内容写入同目录的临时文件（0600、归该账号所有），落盘后原子替换 authorized_keys。
func replaceAuthorizedKeysAt(dir *os.File, uid int, gid int, content []byte) (err error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmpName := "." + authorizedKeysName + ".gpuops-" + hex.EncodeToString(suffix[:])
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
		return fmt.Errorf("设置 authorized_keys 属主失败：%w", err)
	}
	if err := unix.Fchmod(fd, 0o600); err != nil {
		return fmt.Errorf("设置 authorized_keys 权限失败：%w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("写入临时文件失败：%w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("写入临时文件失败：%w", err)
	}
	if err := unix.Renameat(dirFD, tmpName, dirFD, authorizedKeysName); err != nil {
		return fmt.Errorf("替换 authorized_keys 失败：%w", err)
	}
	return nil
}

// writeManagedAuthorizedKeys 更新 homeDir/.ssh/authorized_keys 的托管区块，返回文件是否有改动。
// 内容没有变化时不重写文件；keys 为空且没有 .ssh 或 authorized_keys 时什么也不创建。
func writeManagedAuthorizedKeys(homeDir string, uid int, gid int, keys []string) (bool, error) {
	homeDir = filepath.Clean(strings.TrimSpace(homeDir))
	if !filepath.IsAbs(homeDir) || homeDir == "/" {
		return false, fmt.Errorf("家目录不合法：%s", homeDir)
	}
	homeFD, err := unix.Open(homeDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("打开家目录失败：path=%s err=%w", homeDir, err)
	}
	home := os.NewFile(uintptr(homeFD), homeDir)
	defer func() { _ = home.Close() }()
	// 家目录路径可能经过用户可写的上级目录，被换成指向 /root 等目录的符号链接：以打开后的属主为准。
	var st unix.Stat_t
	if err := unix.Fstat(homeFD, &st); err != nil {
		return false, fmt.Errorf("读取家目录信息失败：%w", err)
	}
	if int(st.Uid) != uid {
		return false, fmt.Errorf("家目录不属于该账号（uid=%d）：%s", st.Uid, homeDir)
	}

	dir, err := openManagedSSHDir(home, uid, gid, len(keys) > 0)
	if err != nil || dir == nil {
		return false, err
	}
	defer func() { _ = dir.Close() }()

	existing, perm, found, err := readAuthorizedKeysAt(dir, uid, gid)
	if err != nil {
		return false, err
	}
	next, err := replaceManagedKeyBlock(existing, keys)
	if err != nil {
		return false, err
	}
	// 文件已是目标内容且权限不会让 sshd 忽略它：不重写，保留原来的修改时间。
	if bytes.Equal(existing, next) && (!found || perm&0o022 == 0) {
		return false, nil
	}
	if err := replaceAuthorizedKeysAt(dir, uid, gid, next); err != nil {
		return false, err
	}
	return true, nil
}

// syncManagedSSHKeys 执行 sync_ssh_keys 动作。账号必须已存在，系统账号一律拒绝。
func (a *NodeAgent) syncManagedSSHKeys(username string, publicKeys []string, reason string) error {
	username = strings.TrimSpace(username)
	if !localUsernamePattern.MatchString(username) {
		return fmt.Errorf("非法本地账号名：%s", username)
	}
	keys, err := normalizeManagedSSHKeys(publicKeys)
	if err != nil {
		return err
	}
	sysUser, err := user.Lookup(username)
	if err != nil {
		return fmt.Errorf("节点上没有该账号：%w", err)
	}
	uid, err := strconv.Atoi(sysUser.Uid)
	if err != nil {
		return fmt.Errorf("解析 uid 失败：%w", err)
	}
	gid, err := strconv.Atoi(sysUser.Gid)
	if err != nil {
		return fmt.Errorf("解析 gid 失败：%w", err)
	}
	if username == "root" || isSystemAccountUID(int64(uid)) {
		return fmt.Errorf("系统账号 %s 不支持同步公钥", username)
	}
	changed, err := writeManagedAuthorizedKeys(sysUser.HomeDir, uid, gid, keys)
	if err != nil {
		return err
	}
	log.Printf("执行 sync_ssh_keys：user=%s keys=%d changed=%v reason=%s", username, len(keys), changed, strings.TrimSpace(reason))
	return nil
}
