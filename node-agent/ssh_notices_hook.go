package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// SSH 登录提醒的登录脚本。
//
// bash、dash 等登录 shell 经 /etc/profile 加载 /etc/profile.d/*.sh。Ubuntu / Debian 的 zsh 不读 /etc/profile
// （自带的 /etc/zsh/zprofile 只有注释），因此在 zprofile 末尾加一个托管区块，以 sh 兼容模式加载同一个脚本。
// 放在 zprofile 而不是 zshrc：只有登录 shell 会读它，并且先于用户自己的 ~/.zshrc。

const (
	defaultSSHNoticeProfileScript = "/etc/profile.d/99-gpuops-notices.sh"
	defaultSSHNoticeZshProfile    = "/etc/zsh/zprofile"

	sshNoticeScriptMarker = "# GPU-OPS SSH NOTICES"

	sshNoticeZshBegin = "# BEGIN GPU-OPS SSH NOTICES"
	sshNoticeZshEnd   = "# END GPU-OPS SSH NOTICES"

	maxShellProfileBytes = 1 << 20
)

// sshNoticeProfileTemplate 是登录脚本，只用 POSIX sh 语法；%[1]s 为横幅目录（须已通过 sshNoticePathPattern）。
//
// 脚本由登录 shell 直接加载，出错会影响登录：前三行在非交互、没有终端（scp、rsync、ssh 执行命令）与嵌套 shell 里
// 立即返回；其余部分放在子 shell 里，不在用户的环境里留下变量，失败也只是不显示。
const sshNoticeProfileTemplate = sshNoticeScriptMarker + `
# 由 gpu-node-agent 维护，手工修改会被覆盖。登录时只显示一个框：未读消息已与集群横幅合并，没有未读时只显示横幅。
# 停用：给 gpu-node-agent 设置环境变量 SSH_NOTICES_ENABLED=false 并重启。
case "$-" in *i*) ;; *) return 0 2>/dev/null || exit 0 ;; esac
[ -t 1 ] || return 0 2>/dev/null || exit 0
[ -n "${_GPUOPS_SSH_NOTICE_SHOWN:-}" ] && return 0
export _GPUOPS_SSH_NOTICE_SHOWN=1
(
  name=$(command id -un) || exit 0
  case "$name" in ''|*/*) exit 0 ;; esac
  plain=0
  if [ -n "${NO_COLOR:-}" ] || [ "${TERM:-dumb}" = dumb ]; then plain=1; fi
  skip=0
  if [ -r %[1]s/_banner.skip ]; then
    while IFS= read -r u || [ -n "$u" ]; do
      if [ "$u" = "$name" ]; then skip=1; break; fi
    done < %[1]s/_banner.skip
  fi
  # 优先显示个人文件：横幅启用且不在跳过名单时，它已合并了集群横幅与未读消息，只占一个框。
  merged=0
  if [ "$skip" -eq 0 ] && [ -r %[1]s/_banner.ansi ]; then merged=1; fi
  file=%[1]s/$name.ansi
  if [ "$plain" -eq 1 ]; then file=%[1]s/$name.plain; fi
  if [ -r "$file" ] && [ -s "$file" ]; then
    :
  elif [ "$skip" -eq 0 ]; then
    merged=1
    file=%[1]s/_banner.ansi
    if [ "$plain" -eq 1 ]; then file=%[1]s/_banner.plain; fi
    if [ ! -r "$file" ] || [ ! -s "$file" ]; then file=; fi
  else
    file=
  fi
  if [ -n "$file" ]; then
    if [ "$merged" -eq 1 ] && [ "$plain" -eq 0 ]; then command clear 2>/dev/null || true; fi
    command cat "$file"
    if [ "$merged" -eq 1 ]; then
      host=$(command hostname 2>/dev/null || command uname -n 2>/dev/null || true)
      now=$(command date '+%%Y-%%m-%%d %%H:%%M:%%S %%Z' 2>/dev/null || true)
      if [ "$plain" -eq 0 ]; then
        printf '\033[90m主机: %%s  |  用户: %%s  |  时间: %%s\033[0m\n\n' "$host" "$name" "$now"
      else
        printf '主机: %%s  |  用户: %%s  |  时间: %%s\n\n' "$host" "$name" "$now"
      fi
    fi
  fi
) 2>/dev/null || true
`

func sshNoticeProfileScript(dir string) []byte {
	return fmt.Appendf(nil, sshNoticeProfileTemplate, dir)
}

func sshNoticeZshLines(script string) []string {
	return []string{"if [ -r " + script + " ]; then emulate sh -c '. " + script + "'; fi"}
}

// installHooks 安装登录脚本并接入 zsh；内容已经正确时不重写文件。
func (s *sshNoticeSyncer) installHooks() error {
	script := s.cfg.profileScript
	dir, err := openParentDir(script)
	if err != nil {
		return err
	}
	_, err = ensureFileAt(dir, filepath.Base(script), os.Geteuid(), os.Getegid(), 0o644, sshNoticeProfileScript(s.cfg.dir))
	_ = dir.Close()
	return errors.Join(err, s.updateZshProfile(sshNoticeZshLines(script)))
}

// uninstall 撤销本功能写过的内容：横幅、登录脚本与 zsh 区块。不是 Agent 写的文件不动。
func (s *sshNoticeSyncer) uninstall() {
	errs := []error{s.apply(&SSHNoticesResponse{}), s.updateZshProfile(nil)}
	if raw, err := os.ReadFile(s.cfg.profileScript); err == nil && bytes.HasPrefix(raw, []byte(sshNoticeScriptMarker+"\n")) {
		errs = append(errs, os.Remove(s.cfg.profileScript))
	}
	if err := errors.Join(errs...); err != nil {
		s.agent.logger.Printf("SSH 登录提醒：停用时清理失败：%v", err)
	}
}

// updateZshProfile 更新 zprofile 里的托管区块，lines 为空时移除。文件不存在说明没有安装 zsh，不创建。
func (s *sshNoticeSyncer) updateZshProfile(lines []string) error {
	path := s.cfg.zshProfile
	if path == "" {
		return nil
	}
	dir, err := openParentDir(path)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()

	name := filepath.Base(path)
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil
	case isSymlinkOpenError(err):
		return fmt.Errorf("%s 是符号链接，未接入 zsh", path)
	case err != nil:
		return fmt.Errorf("打开 %s 失败：%w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("读取 %s 信息失败：%w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%s 不是普通文件，未接入 zsh", path)
	}
	existing, err := io.ReadAll(io.LimitReader(f, maxShellProfileBytes+1))
	if err != nil {
		return fmt.Errorf("读取 %s 失败：%w", path, err)
	}
	if len(existing) > maxShellProfileBytes {
		return fmt.Errorf("%s 超过 %d KiB，未接入 zsh", path, maxShellProfileBytes>>10)
	}
	next, err := replaceManagedBlock(existing, sshNoticeZshBegin, sshNoticeZshEnd, lines)
	if err != nil {
		return fmt.Errorf("%s 的托管标记不完整：%w", path, err)
	}
	if bytes.Equal(existing, next) {
		return nil
	}
	return replaceFileAt(dir, name, int(st.Uid), int(st.Gid), st.Mode&0o7777, next)
}

// openParentDir 打开文件所在的目录；目录必须已经存在。
func openParentDir(path string) (*os.File, error) {
	parent := filepath.Dir(path)
	fd, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("打开目录 %s 失败：%w", parent, err)
	}
	return os.NewFile(uintptr(fd), parent), nil
}
