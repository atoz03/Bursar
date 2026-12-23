package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// SSH 登录提醒：定期从控制器取回本节点各账号的未读个人消息，为每个账号写好横幅文件，由登录脚本在用户登录时显示
// （排版见 ssh_notices_render.go，登录脚本见 ssh_notices_hook.go）。
//
// 横幅目录归 root、权限 0711，其他人不能写入，也列不出谁有未读消息；每个文件归对应账号所有、权限 0600，
// 账号本人按文件名打开，同一节点上的用户读不到别人的消息。
// 登录时只读本地文件，不访问网络，控制器不可用不会拖慢登录。用户在网页上读完消息后，下一次同步就会删掉文件。

const (
	defaultSSHNoticeInterval = 60 * time.Second
	defaultSSHNoticeDir      = "/run/gpuops-ssh-notices"
	sshNoticeDirMode         = 0o711

	sshNoticeMaxResponseBytes = 8 << 20
	// 连续这么久取不到新内容就撤下横幅：此时无法得知消息是否已读，继续显示会成为关不掉的提醒。
	sshNoticeMaxStale = time.Hour

	sshNoticeANSISuffix  = ".ansi"
	sshNoticePlainSuffix = ".plain"

	// 集群横幅的三个文件与旧静态横幅的接管文件名。
	sshBannerANSISuffix           = "_banner.ansi"
	sshBannerPlainSuffix          = "_banner.plain"
	sshBannerSkipSuffix           = "_banner.skip"
	sshBannerReservedUsername     = "_banner"
	sshBannerLegacyDisabledSuffix = ".disabled-by-gpuops"
)

// errSSHNoticesUnsupported 表示控制器还没有这个接口。
var errSSHNoticesUnsupported = errors.New("控制器没有 SSH 登录提醒接口")

// sshNoticeUsernamePattern 限制能写成文件名的账号：不含路径分隔符，也不以 . 或 - 开头（临时文件以 . 开头）。
var sshNoticeUsernamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)

// sshNoticePathPattern 限制可配置的路径：它们会原样写进登录脚本，不能含有需要转义的字符。
var sshNoticePathPattern = regexp.MustCompile(`^(/[A-Za-z0-9_.-]+)+$`)

// sshNoticeConfig 的零值表示功能不存在：不读写任何文件。
type sshNoticeConfig struct {
	enabled       bool
	interval      time.Duration
	dir           string
	profileScript string
	zshProfile    string // 为空时不处理 zsh
	// legacyBanner 是旧的静态横幅路径；为空时不接管旧横幅，只有通过 SSH_NOTICES_LEGACY_BANNER 显式设置才启用。
	legacyBanner string
}

func sshNoticeConfigFromEnv(getenv func(string) string) sshNoticeConfig {
	cfg := sshNoticeConfig{
		enabled:       true,
		interval:      defaultSSHNoticeInterval,
		dir:           defaultSSHNoticeDir,
		profileScript: defaultSSHNoticeProfileScript,
		zshProfile:    defaultSSHNoticeZshProfile,
	}
	switch strings.ToLower(strings.TrimSpace(getenv("SSH_NOTICES_ENABLED"))) {
	case "0", "false", "no", "off":
		cfg.enabled = false
	}
	if v, err := strconv.Atoi(strings.TrimSpace(getenv("SSH_NOTICES_SYNC_INTERVAL_SECONDS"))); err == nil && v > 0 {
		cfg.interval = time.Duration(v) * time.Second
	}
	if v := strings.TrimSpace(getenv("SSH_NOTICES_DIR")); v != "" {
		cfg.dir = filepath.Clean(v)
	}
	if v := strings.TrimSpace(getenv("SSH_NOTICES_PROFILE_SCRIPT")); v != "" {
		cfg.profileScript = filepath.Clean(v)
	}
	if v := strings.TrimSpace(getenv("SSH_NOTICES_LEGACY_BANNER")); v != "" {
		cfg.legacyBanner = filepath.Clean(v)
	}
	switch v := strings.TrimSpace(getenv("SSH_NOTICES_ZSH_PROFILE")); strings.ToLower(v) {
	case "":
	case "off", "none", "false", "0":
		cfg.zshProfile = ""
	default:
		cfg.zshProfile = filepath.Clean(v)
	}
	return cfg
}

func (c sshNoticeConfig) validate() error {
	paths := [][2]string{{"SSH_NOTICES_DIR", c.dir}, {"SSH_NOTICES_PROFILE_SCRIPT", c.profileScript}}
	if c.zshProfile != "" {
		paths = append(paths, [2]string{"SSH_NOTICES_ZSH_PROFILE", c.zshProfile})
	}
	if c.legacyBanner != "" {
		paths = append(paths, [2]string{"SSH_NOTICES_LEGACY_BANNER", c.legacyBanner})
	}
	for _, p := range paths {
		if !sshNoticePathPattern.MatchString(p[1]) {
			return fmt.Errorf("%s 必须是绝对路径，且只含字母、数字与 . _ - /：%q", p[0], p[1])
		}
	}
	return nil
}

type sshNoticeSyncer struct {
	agent *NodeAgent
	cfg   sshNoticeConfig
	// lookup 返回可以写横幅的本机账号；账号不存在或是系统账号时 ok=false。测试中可替换。
	lookup func(username string) (uid int, gid int, ok bool)

	etag    string
	current *SSHNoticesResponse // 应当显示的内容；nil 表示启动后还没有拿到过
	freshAt time.Time           // 最近一次确认 current 有效的时间

	logged map[string]string // 各环节最近一次记过日志的状态
}

func newSSHNoticeSyncer(a *NodeAgent, cfg sshNoticeConfig) *sshNoticeSyncer {
	return &sshNoticeSyncer{agent: a, cfg: cfg, lookup: lookupSSHNoticeAccount, freshAt: time.Now(), logged: map[string]string{}}
}

func lookupSSHNoticeAccount(username string) (int, int, bool) {
	u, err := user.Lookup(username)
	if err != nil {
		return 0, 0, false
	}
	uid, uidErr := strconv.Atoi(u.Uid)
	gid, gidErr := strconv.Atoi(u.Gid)
	if uidErr != nil || gidErr != nil || isSystemAccountUID(int64(uid)) {
		return 0, 0, false
	}
	return uid, gid, true
}

// runSSHNotices 立即同步一次，之后按间隔重复，直到 ctx 结束。
// 退出时撤下横幅：没有 Agent 更新它们，用户读完消息后横幅也不会消失。
func (a *NodeAgent) runSSHNotices(ctx context.Context) {
	cfg := a.sshNotices
	if cfg.dir == "" {
		return
	}
	s := newSSHNoticeSyncer(a, cfg)
	if err := cfg.validate(); err != nil {
		a.logger.Printf("SSH 登录提醒配置错误，已停用：%v", err)
		return
	}
	if !cfg.enabled {
		s.uninstall()
		return
	}
	ticker := time.NewTicker(cfg.interval)
	defer ticker.Stop()
	for {
		s.step(ctx)
		select {
		case <-ctx.Done():
			if err := s.apply(&SSHNoticesResponse{}); err != nil {
				a.logger.Printf("SSH 登录提醒：退出前清理横幅失败：%v", err)
			}
			return
		case <-ticker.C:
		}
	}
}

// step 执行一轮同步。提醒只是附加功能，处理某条消息时即使崩溃，也不能中断同一进程里的上报与限额。
func (s *sshNoticeSyncer) step(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			s.logOnChange("panic", fmt.Sprint(r), "同步时崩溃，下一轮重试：%v", r)
		}
	}()
	if err := s.installHooks(); err != nil {
		s.logOnChange("hooks", err.Error(), "安装登录脚本失败：%v", err)
	} else {
		s.logOnChange("hooks", "", "登录脚本已恢复正常")
	}
	s.sync(ctx)
}

// logOnChange 只在某个环节的状态变化时记一行。state 为空表示正常，从未出错时不记。
func (s *sshNoticeSyncer) logOnChange(part string, state string, format string, args ...any) {
	if s.logged[part] == state {
		return
	}
	s.logged[part] = state
	s.agent.logger.Printf("SSH 登录提醒："+format, args...)
}

func (s *sshNoticeSyncer) sync(ctx context.Context) {
	resp, err := s.fetch(ctx)
	switch {
	case ctx.Err() != nil:
		return
	case err == nil:
		s.current, s.freshAt = resp, time.Now()
		s.logOnChange("fetch", "", "已恢复同步")
	case errors.Is(err, errSSHNoticesUnsupported):
		s.current, s.etag = &SSHNoticesResponse{}, ""
		s.logOnChange("fetch", "unsupported", "控制器没有该接口（版本较旧），升级后自动生效")
	default:
		_, reason := classifyReportError(ctx, err)
		s.logOnChange("fetch", reason, "取回未读消息失败，暂时保留现有横幅：%v", err)
		if time.Since(s.freshAt) > sshNoticeMaxStale {
			s.current, s.etag = &SSHNoticesResponse{}, ""
		}
	}
	if s.current == nil {
		return
	}
	// 内容没有变化也要核对一遍：文件可能被删改，账号的 UID 可能刚被调整，账号也可能刚刚创建。
	if err := s.apply(s.current); err != nil {
		s.logOnChange("apply", err.Error(), "写入横幅失败：%v", err)
	} else {
		s.logOnChange("apply", "", "写入横幅已恢复正常")
	}
}

// fetch 取回未读消息；控制器回答 304 时返回上次的内容。
func (s *sshNoticeSyncer) fetch(ctx context.Context) (*SSHNoticesResponse, error) {
	a := s.agent
	q := url.Values{}
	q.Set("node_id", a.nodeID)
	u := strings.TrimRight(a.controllerURL, "/") + "/api/agent/ssh-notices?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Agent-Token", a.agentToken)
	if s.etag != "" {
		req.Header.Set("If-None-Match", s.etag)
	}
	res, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	switch {
	case res.StatusCode == http.StatusNotModified && s.etag != "":
		return s.current, nil
	case res.StatusCode == http.StatusNotFound:
		return nil, errSSHNoticesUnsupported
	case res.StatusCode != http.StatusOK:
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4*1024))
		return nil, &controllerStatusError{StatusCode: res.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	var out SSHNoticesResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, sshNoticeMaxResponseBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("解析响应失败：%w", err)
	}
	if out.NodeID != a.nodeID {
		return nil, fmt.Errorf("响应属于其他节点：%q", out.NodeID)
	}
	s.etag = res.Header.Get("ETag")
	return &out, nil
}

// apply 让横幅目录与 resp 一致：为有未读消息的账号写文件，写集群横幅，删除其余的横幅。
func (s *sshNoticeSyncer) apply(resp *SSHNoticesResponse) error {
	bannerEnabled := resp.Banner != nil && resp.Banner.Enabled
	dir, err := openSSHNoticeDir(s.cfg.dir, len(resp.Users) > 0 || bannerEnabled)
	if err != nil {
		return err
	}
	if dir == nil {
		// 横幅目录还没建或已被清掉时也要恢复旧静态横幅。
		if !bannerEnabled {
			return s.restoreLegacyBanner()
		}
		return nil
	}
	defer func() { _ = dir.Close() }()

	var errs []error
	keep := make(map[string]bool, 3+2*len(resp.Users))
	bannerOK := true
	if bannerEnabled {
		ansi, plain := renderSSHBanner(*resp.Banner, resp.PublicBaseURL)
		skip := sshBannerSkipFile(resp.Banner.SkipUsers)
		for _, file := range []struct {
			name    string
			content []byte
		}{{sshBannerANSISuffix, ansi}, {sshBannerPlainSuffix, plain}, {sshBannerSkipSuffix, skip}} {
			if _, err := ensureFileAt(dir, file.name, os.Geteuid(), os.Getegid(), 0o644, file.content); err != nil {
				errs = append(errs, err)
				bannerOK = false
				continue
			}
			keep[file.name] = true
		}
	}
	for _, u := range resp.Users {
		if u.UnreadCount <= 0 || u.LocalUsername == sshBannerReservedUsername || !sshNoticeUsernamePattern.MatchString(u.LocalUsername) {
			continue
		}
		uid, gid, ok := s.lookup(u.LocalUsername)
		if !ok {
			continue
		}
		var ansi, plain []byte
		if bannerEnabled && !isSkippedByBanner(u.LocalUsername, resp.Banner.SkipUsers) {
			ansi, plain = renderSSHCombinedBannerAndNotices(*resp.Banner, u, resp.PublicBaseURL)
		} else {
			ansi, plain = renderSSHNotices(u, resp.PublicBaseURL)
		}
		for _, file := range []struct {
			name    string
			content []byte
		}{{u.LocalUsername + sshNoticeANSISuffix, ansi}, {u.LocalUsername + sshNoticePlainSuffix, plain}} {
			// 写不进去时不保留旧文件：里面可能是已经读过的消息。
			if _, err := ensureFileAt(dir, file.name, uid, gid, 0o600, file.content); err != nil {
				errs = append(errs, err)
				continue
			}
			keep[file.name] = true
		}
	}
	if err := removeSSHNoticeFiles(dir, keep); err != nil {
		errs = append(errs, err)
	}
	// 旧静态横幅接管：横幅启用时改名为 .disabled-by-gpuops；停用、旧控制器或退出时恢复。
	if bannerEnabled && bannerOK {
		if err := s.disableLegacyBanner(); err != nil {
			errs = append(errs, err)
		}
	} else if !bannerEnabled {
		if err := s.restoreLegacyBanner(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// isSkippedByBanner 判断账号是否在集群横幅的跳过名单里；名单项按写入 _banner.skip 的规则去掉首尾空白。
func isSkippedByBanner(username string, skipUsers []string) bool {
	for _, raw := range skipUsers {
		if name := strings.TrimSpace(raw); name != "" && name == username {
			return true
		}
	}
	return false
}

// sshBannerSkipFile 生成 _banner.skip 的内容：每行一个合法账号名，去重。
func sshBannerSkipFile(users []string) []byte {
	seen := make(map[string]struct{}, len(users))
	lines := make([]string, 0, len(users))
	for _, raw := range users {
		name := strings.TrimSpace(raw)
		if name == "" || name == sshBannerReservedUsername || !sshNoticeUsernamePattern.MatchString(name) {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		lines = append(lines, name)
	}
	if len(lines) == 0 {
		return nil
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// openSSHNoticeDir 打开横幅目录。不存在时：create 为 true 则以 sshNoticeDirMode 创建，否则返回 nil。
// 目录必须归 Agent 自己所有且其他人不可写，否则别人可以把文件换成符号链接或伪造的内容。
func openSSHNoticeDir(path string, create bool) (*os.File, error) {
	created := false
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("创建横幅目录失败：%w", err)
		}
		switch err := unix.Mkdir(path, sshNoticeDirMode); {
		case err == nil:
			created = true
		case !errors.Is(err, unix.EEXIST):
			return nil, fmt.Errorf("创建横幅目录失败：path=%s err=%w", path, err)
		}
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT) && !create:
		return nil, nil
	case isSymlinkOpenError(err):
		return nil, fmt.Errorf("横幅目录是符号链接或不是目录，已拒绝写入：%s", path)
	case err != nil:
		return nil, fmt.Errorf("打开横幅目录失败：path=%s err=%w", path, err)
	}
	dir := os.NewFile(uintptr(fd), path)
	if err := checkSSHNoticeDir(dir, created); err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

func checkSSHNoticeDir(dir *os.File, created bool) error {
	fd := int(dir.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("读取横幅目录信息失败：%w", err)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("横幅目录不归 Agent 所有，已拒绝写入：path=%s uid=%d", dir.Name(), st.Uid)
	}
	mode := st.Mode & 0o7777
	// 早期版本创建的目录是 0755，收紧成现在的权限。只认默认的目录名，不去改其他已有目录的权限：
	// 路径可能误配成 /tmp 或 /root 这样的目录。
	legacy := mode == 0o755 && filepath.Base(dir.Name()) == filepath.Base(defaultSSHNoticeDir)
	if created || legacy {
		// mkdir 的权限受 umask 影响，创建之后也要显式设置。
		if err := unix.Fchmod(fd, sshNoticeDirMode); err != nil {
			return fmt.Errorf("设置横幅目录权限失败：%w", err)
		}
		return nil
	}
	if mode&0o022 != 0 || mode&0o001 == 0 {
		return fmt.Errorf("横幅目录必须允许其他用户进入但不能写入（0711），已拒绝写入：path=%s mode=%04o", dir.Name(), mode)
	}
	return nil
}

// removeSSHNoticeFiles 删除不在 keep 里的横幅，以及写到一半留下的临时文件；其他文件不动。
func removeSSHNoticeFiles(dir *os.File, keep map[string]bool) error {
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("读取横幅目录失败：%w", err)
	}
	var errs []error
	for _, name := range names {
		if keep[name] || !isSSHNoticeFile(name) {
			continue
		}
		if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			errs = append(errs, fmt.Errorf("删除 %s 失败：%w", name, err))
		}
	}
	return errors.Join(errs...)
}

func isSSHNoticeFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return strings.Contains(name, managedTempInfix)
	}
	if name == sshBannerANSISuffix || name == sshBannerPlainSuffix || name == sshBannerSkipSuffix {
		return true
	}
	username, ok := strings.CutSuffix(name, sshNoticeANSISuffix)
	if !ok {
		username, ok = strings.CutSuffix(name, sshNoticePlainSuffix)
	}
	return ok && sshNoticeUsernamePattern.MatchString(username)
}

// legacyBannerPath 返回旧静态横幅的路径；未显式配置时为空，表示不接管旧横幅。
func (s *sshNoticeSyncer) legacyBannerPath() string {
	return s.cfg.legacyBanner
}

// openLegacyRegular 打开旧横幅目录中的普通文件，不跟随符号链接；不存在、是链接或不是普通文件时返回 nil。
func openLegacyRegular(dir *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, nil
	case isSymlinkOpenError(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("打开 %s 失败：%w", name, err)
	}
	f := os.NewFile(uintptr(fd), name)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("读取 %s 信息失败：%w", name, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = f.Close()
		return nil, nil
	}
	return f, nil
}

// disableLegacyBanner 把旧静态横幅改名为 .disabled-by-gpuops，避免与动态横幅重复显示。
func (s *sshNoticeSyncer) disableLegacyBanner() error {
	if s.legacyBannerPath() == "" {
		return nil
	}
	dir, err := openParentDir(s.legacyBannerPath())
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()

	active := filepath.Base(s.legacyBannerPath())
	f, err := openLegacyRegular(dir, active)
	if err != nil || f == nil {
		return err
	}
	_ = f.Close()
	disabled := active + sshBannerLegacyDisabledSuffix
	if err := unix.Renameat(int(dir.Fd()), active, int(dir.Fd()), disabled); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("停用旧静态横幅失败：%w", err)
	}
	return nil
}

// restoreLegacyBanner 在动态横幅未启用或已卸载时恢复旧静态横幅；两个文件都存在时保留现状。
func (s *sshNoticeSyncer) restoreLegacyBanner() error {
	if s.legacyBannerPath() == "" {
		return nil
	}
	dir, err := openParentDir(s.legacyBannerPath())
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()

	active := filepath.Base(s.legacyBannerPath())
	// 旧横幅已存在（或它是符号链接）时不覆盖。
	if f, err := openLegacyRegular(dir, active); err != nil || f != nil {
		if f != nil {
			_ = f.Close()
		}
		return err
	}
	if _, err := unix.Openat(int(dir.Fd()), active, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0); err == nil {
		return nil
	} else if !errors.Is(err, unix.ENOENT) {
		return nil
	}
	disabled := active + sshBannerLegacyDisabledSuffix
	f, err := openLegacyRegular(dir, disabled)
	if err != nil || f == nil {
		return err
	}
	_ = f.Close()
	if err := unix.Renameat(int(dir.Fd()), disabled, int(dir.Fd()), active); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("恢复旧静态横幅失败：%w", err)
	}
	return nil
}
