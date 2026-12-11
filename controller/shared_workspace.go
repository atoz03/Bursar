package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// sharedWorkspaceDirPerm 与 sudoers 放行的 `install -d -m 0755`、`chmod 0755` 一致。
	sharedWorkspaceDirPerm uint32 = 0o755
	unixSetgidBit          uint32 = 0o2000
	// unixModeBits 覆盖权限位与 setuid/setgid/sticky 三个特殊位。
	unixModeBits uint32 = 0o7777
)

// runSharedWorkspacePrivilegedCommand 执行共享工作目录的 install/chown/chmod，测试中会被替换。
var runSharedWorkspacePrivilegedCommand = runControllerPrivilegedCommand

func controllerPrivilegedCommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	if os.Geteuid() == 0 {
		return exec.CommandContext(ctx, name, args...)
	}
	return exec.CommandContext(ctx, "sudo", append([]string{"-n", name}, args...)...)
}

func runControllerPrivilegedCommand(ctx context.Context, name string, args ...string) error {
	out, err := controllerPrivilegedCommandContext(ctx, name, args...).CombinedOutput()
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(out))
	if strings.Contains(msg, "a password is required") || strings.Contains(msg, "需要密码") {
		return fmt.Errorf("%s %v 失败：控制器运行用户缺少 sudo -n 权限 out=%s", name, args, msg)
	}
	return fmt.Errorf("%s %v 失败：%w out=%s", name, args, err, msg)
}

// sharedWorkspaceDirExpectedMode 返回 `install -d -m 0755` 与 `chmod 0755` 执行后目录应有的
// 完整模式位：0755，加上从 setgid 父目录继承的 setgid 位。GNU install/chmod 使用数字模式时
// 保留目录已有的 setuid/setgid 位，期望值与这一结果一致，修正后的目录才会被判定为已就绪。
func sharedWorkspaceDirExpectedMode(path string) (uint32, error) {
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return 0, err
	}
	mode := sharedWorkspaceDirPerm
	if parent.Mode()&os.ModeSetgid != 0 {
		mode |= unixSetgidBit
	}
	return mode, nil
}

// sharedWorkspaceDirMatches 判断 path 本身（不跟随符号链接）是否已是 uid:gid 所有、
// 权限位与 setuid/setgid/sticky 位都等于 mode 的目录。
func sharedWorkspaceDirMatches(path string, uid int, gid int, mode uint32) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int64(st.Uid) == int64(uid) &&
		int64(st.Gid) == int64(gid) &&
		uint32(st.Mode)&unixModeBits == mode&unixModeBits
}

// ensureSharedWorkspaceDirOnController 确保 path 是 uid:gid 所有、权限 0755 的目录。
// 目录已符合期望时不调用任何特权命令并返回 false；返回 true 表示本次执行了修正。
func ensureSharedWorkspaceDirOnController(ctx context.Context, path string, uid int, gid int) (bool, error) {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" || path == "." || path == "/" {
		return false, fmt.Errorf("共享目录路径非法：%s", path)
	}
	if mode, err := sharedWorkspaceDirExpectedMode(path); err == nil && sharedWorkspaceDirMatches(path, uid, gid, mode) {
		return false, nil
	}
	if err := runSharedWorkspacePrivilegedCommand(
		ctx,
		"install",
		"-d",
		"-m", "0755",
		"-o", strconv.Itoa(uid),
		"-g", strconv.Itoa(gid),
		path,
	); err != nil {
		return false, err
	}
	if err := runSharedWorkspacePrivilegedCommand(ctx, "chown", fmt.Sprintf("%d:%d", uid, gid), path); err != nil {
		return false, err
	}
	if err := runSharedWorkspacePrivilegedCommand(ctx, "chmod", "0755", path); err != nil {
		return false, err
	}
	return true, nil
}

// sharedWorkspaceDirKey 标识一个已确认的目录：规范化路径与期望的属主 UID/GID。
type sharedWorkspaceDirKey struct {
	path string
	uid  int
	gid  int
}

type sharedWorkspaceDirsResult struct {
	nodePath       string
	clusterPath    string
	nodeChanged    bool
	clusterChanged bool
	clusterReused  bool
}

func (s *Server) sharedWorkspaceDirPaths(nodeID string, sharedWorkspaceUsername string) (string, string, error) {
	nodeRoot := filepath.Clean(strings.TrimSpace(s.cfg.SharedNodeRoot))
	clusterRoot := filepath.Clean(strings.TrimSpace(s.cfg.SharedClusterRoot))
	nodeBase := filepath.Join(nodeRoot, nodeID)
	clusterBase := clusterRoot

	if info, err := os.Stat(nodeBase); err != nil || !info.IsDir() {
		if err != nil {
			return "", "", fmt.Errorf("节点共享根目录不可用：%s err=%w", nodeBase, err)
		}
		return "", "", fmt.Errorf("节点共享根目录不是目录：%s", nodeBase)
	}
	if info, err := os.Stat(clusterBase); err != nil || !info.IsDir() {
		if err != nil {
			return "", "", fmt.Errorf("集群共享根目录不可用：%s err=%w", clusterBase, err)
		}
		return "", "", fmt.Errorf("集群共享根目录不是目录：%s", clusterBase)
	}
	return filepath.Join(nodeBase, sharedWorkspaceUsername), filepath.Join(clusterBase, sharedWorkspaceUsername), nil
}

// ensureSharedWorkspaceDirPair 先准备节点目录，再准备集群目录。confirmedCluster 非 nil 时，
// 同一轮中已确认的集群目录（规范化路径 + UID + GID）不再重复检查；目录确认成功后才登记，
// 失败的目录由同一用户的下一条映射重试。节点目录每条映射都会处理。
func (s *Server) ensureSharedWorkspaceDirPair(
	ctx context.Context,
	nodeID string,
	sharedWorkspaceUsername string,
	platformUID int,
	confirmedCluster map[sharedWorkspaceDirKey]struct{},
) (sharedWorkspaceDirsResult, error) {
	var res sharedWorkspaceDirsResult
	nodePath, clusterPath, err := s.sharedWorkspaceDirPaths(nodeID, sharedWorkspaceUsername)
	if err != nil {
		return res, err
	}
	res.nodePath = nodePath
	res.clusterPath = clusterPath

	changed, err := ensureSharedWorkspaceDirOnController(ctx, nodePath, platformUID, platformUID)
	if err != nil {
		return res, fmt.Errorf("准备节点共享工作目录失败：%s err=%w", nodePath, err)
	}
	res.nodeChanged = changed

	key := sharedWorkspaceDirKey{path: filepath.Clean(clusterPath), uid: platformUID, gid: platformUID}
	if _, ok := confirmedCluster[key]; ok {
		res.clusterReused = true
		return res, nil
	}
	changed, err = ensureSharedWorkspaceDirOnController(ctx, clusterPath, platformUID, platformUID)
	if err != nil {
		return res, fmt.Errorf("准备集群共享工作目录失败：%s err=%w", clusterPath, err)
	}
	res.clusterChanged = changed
	if confirmedCluster != nil {
		confirmedCluster[key] = struct{}{}
	}
	return res, nil
}

func (s *Server) ensureSharedWorkspaceDirsOnController(ctx context.Context, nodeID string, sharedWorkspaceUsername string, platformUID int) error {
	nodeID = strings.TrimSpace(nodeID)
	sharedWorkspaceUsername = strings.TrimSpace(sharedWorkspaceUsername)
	if nodeID == "" || sharedWorkspaceUsername == "" || platformUID <= 0 {
		return nil
	}
	res, err := s.ensureSharedWorkspaceDirPair(ctx, nodeID, sharedWorkspaceUsername, platformUID, nil)
	if err != nil {
		return err
	}
	log.Printf("控制器共享工作目录已就绪：node=%s billing=%s uid=%d node_path=%s cluster_path=%s", nodeID, sharedWorkspaceUsername, platformUID, res.nodePath, res.clusterPath)
	return nil
}

func (s *Server) ensureSharedWorkspaceDirsOnControllerWithTimeout(nodeID string, sharedWorkspaceUsername string, platformUID int, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return s.ensureSharedWorkspaceDirsOnController(ctx, nodeID, sharedWorkspaceUsername, platformUID)
}

// sharedWorkspaceCompensation 汇总一次启动补偿。
type sharedWorkspaceCompensation struct {
	confirmed     int // 节点目录与集群目录均已就绪的映射数
	changedDirs   int // 执行了 install/chown/chmod 的目录数
	reusedCluster int // 集群目录在本轮已确认、未重复检查的映射数
	failed        int // 读取 UID 或准备目录失败的映射数
}

func (s *Server) ensureHistoricalSharedWorkspaceDirs(ctx context.Context) {
	rows, err := s.store.ListUserNodeAccountsWithFilter(ctx, "", "", "", 20000)
	if err != nil {
		log.Printf("[warn] 启动补偿共享工作目录失败：读取映射列表失败 err=%v", err)
		return
	}
	s.compensateSharedWorkspaceDirs(ctx, rows, s.ensureBillingPlatformUID)
}

func (s *Server) compensateSharedWorkspaceDirs(
	ctx context.Context,
	rows []UserNodeAccount,
	platformUIDOf func(context.Context, string) (int, error),
) sharedWorkspaceCompensation {
	var out sharedWorkspaceCompensation
	confirmedCluster := make(map[sharedWorkspaceDirKey]struct{})
	// 同一账号在多台节点上都有映射；一轮补偿里每个账号只查一次平台 UID（该查询会加锁并可能分配 UID）。
	// 只缓存成功结果：查询失败时由该账号的下一条映射重试。
	platformUIDCache := make(map[string]int)
	for _, row := range rows {
		nodeID := strings.TrimSpace(row.NodeID)
		billing := strings.TrimSpace(row.BillingUsername)
		if nodeID == "" || billing == "" {
			continue
		}
		platformUID, cached := platformUIDCache[billing]
		var uidErr error
		if !cached {
			platformUID, uidErr = platformUIDOf(ctx, billing)
			if uidErr == nil {
				platformUIDCache[billing] = platformUID
			}
		}
		if uidErr != nil {
			out.failed++
			log.Printf("[warn] 启动补偿共享工作目录失败：读取平台 UID 失败 node=%s billing=%s err=%v", nodeID, billing, uidErr)
			continue
		}
		if platformUID <= 0 {
			continue
		}
		res, err := s.ensureSharedWorkspaceDirPair(ctx, nodeID, billing, platformUID, confirmedCluster)
		if res.nodeChanged {
			out.changedDirs++
		}
		if err != nil {
			out.failed++
			log.Printf("[warn] 启动补偿共享工作目录失败：node=%s billing=%s uid=%d err=%v", nodeID, billing, platformUID, err)
			continue
		}
		if res.clusterChanged {
			out.changedDirs++
		}
		if res.clusterReused {
			out.reusedCluster++
		}
		if res.nodeChanged || res.clusterChanged {
			log.Printf("启动补偿已修正共享工作目录：node=%s billing=%s uid=%d node_path=%s node_changed=%v cluster_path=%s cluster_changed=%v",
				nodeID, billing, platformUID, res.nodePath, res.nodeChanged, res.clusterPath, res.clusterChanged)
		}
		out.confirmed++
	}
	if out.confirmed > 0 || out.failed > 0 {
		log.Printf("启动补偿共享工作目录完成：已确认 %d 个映射目录，修正 %d 个目录，复用已确认集群目录 %d 次，失败 %d 个映射",
			out.confirmed, out.changedDirs, out.reusedCluster, out.failed)
	}
	return out
}
