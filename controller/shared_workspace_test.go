package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"syscall"
	"testing"
)

type sharedWorkspaceCall struct {
	name string
	args []string
}

func (c sharedWorkspaceCall) path() string {
	if len(c.args) == 0 {
		return ""
	}
	return c.args[len(c.args)-1]
}

// stubSharedWorkspaceCommands records every privileged call made during the test.
// fail, when set, decides the error returned for a call.
func stubSharedWorkspaceCommands(t *testing.T, fail func(call sharedWorkspaceCall) error) *[]sharedWorkspaceCall {
	t.Helper()
	calls := &[]sharedWorkspaceCall{}
	prev := runSharedWorkspacePrivilegedCommand
	runSharedWorkspacePrivilegedCommand = func(_ context.Context, name string, args ...string) error {
		call := sharedWorkspaceCall{name: name, args: append([]string(nil), args...)}
		*calls = append(*calls, call)
		if fail != nil {
			return fail(call)
		}
		return nil
	}
	t.Cleanup(func() { runSharedWorkspacePrivilegedCommand = prev })
	return calls
}

// makeDirWithMode creates path and sets exactly mode, permission and special bits included.
func makeDirWithMode(t *testing.T, path string, mode uint32) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	if got := unixModeOf(t, path); got != mode {
		t.Skipf("filesystem did not keep mode %04o on %s (got %04o)", mode, path, got)
	}
}

func unixModeOf(t *testing.T, path string) uint32 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Mask independently of unixModeBits so the helper cannot hide a bug in it.
	return uint32(info.Sys().(*syscall.Stat_t).Mode) & 0o7777
}

// newModeTestBase returns a 0755 directory without special bits, whatever TMPDIR carries.
func newModeTestBase(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "base")
	makeDirWithMode(t, base, 0o755)
	return base
}

func remediationCalls(path string, uid int, gid int) []sharedWorkspaceCall {
	return []sharedWorkspaceCall{
		{name: "install", args: []string{"-d", "-m", "0755", "-o", strconv.Itoa(uid), "-g", strconv.Itoa(gid), path}},
		{name: "chown", args: []string{strconv.Itoa(uid) + ":" + strconv.Itoa(gid), path}},
		{name: "chmod", args: []string{"0755", path}},
	}
}

func TestEnsureSharedWorkspaceDirSkipsDirectoryAlreadyInPlace(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	base := newModeTestBase(t)
	plain := filepath.Join(base, "plain")
	makeDirWithMode(t, plain, 0o755)
	// A directory created under a setgid parent inherits setgid, and install -d/chmod 0755 keep it.
	setgidParent := filepath.Join(base, "setgid-root")
	makeDirWithMode(t, setgidParent, 0o2755)
	inherited := filepath.Join(setgidParent, "user")
	makeDirWithMode(t, inherited, 0o2755)
	// The sticky bit of a parent is not inherited.
	stickyParent := filepath.Join(base, "sticky-root")
	makeDirWithMode(t, stickyParent, 0o1755)
	underSticky := filepath.Join(stickyParent, "user")
	makeDirWithMode(t, underSticky, 0o755)

	calls := stubSharedWorkspaceCommands(t, nil)
	for _, path := range []string{plain, inherited, underSticky, plain + "/", " " + inherited + " "} {
		changed, err := ensureSharedWorkspaceDirOnController(context.Background(), path, uid, gid)
		if err != nil || changed {
			t.Fatalf("%q: changed=%v err=%v, want no change", path, changed, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("directories already in place ran privileged commands: %+v", *calls)
	}
}

func TestSharedWorkspaceDirMatchesComparesSpecialBits(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	cases := []struct {
		name   string
		actual uint32
		want   uint32
		match  bool
	}{
		{name: "plain", actual: 0o755, want: 0o755, match: true},
		{name: "setgid", actual: 0o2755, want: 0o2755, match: true},
		{name: "sticky", actual: 0o1755, want: 0o1755, match: true},
		{name: "setuid", actual: 0o4755, want: 0o4755, match: true},
		{name: "all-special", actual: 0o7755, want: 0o7755, match: true},
		{name: "extra-setuid", actual: 0o4755, want: 0o755, match: false},
		{name: "extra-setgid", actual: 0o2755, want: 0o755, match: false},
		{name: "extra-sticky", actual: 0o1755, want: 0o755, match: false},
		{name: "missing-setgid", actual: 0o755, want: 0o2755, match: false},
		{name: "missing-sticky", actual: 0o2755, want: 0o3755, match: false},
		{name: "group-write", actual: 0o775, want: 0o755, match: false},
		{name: "owner-only", actual: 0o700, want: 0o755, match: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(newModeTestBase(t), "dir")
			makeDirWithMode(t, dir, tc.actual)
			if got := sharedWorkspaceDirMatches(dir, uid, gid, tc.want); got != tc.match {
				t.Fatalf("mode %04o vs want %04o: match=%v, want %v", tc.actual, tc.want, got, tc.match)
			}
		})
	}
}

func TestEnsureSharedWorkspaceDirRemediatesMismatch(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	cases := []struct {
		name    string
		prepare func(t *testing.T, base string) string
		uid     int
		gid     int
	}{
		{name: "uid", uid: uid + 1, gid: gid, prepare: dirWithMode(0o755)},
		{name: "gid", uid: uid, gid: gid + 1, prepare: dirWithMode(0o755)},
		{name: "group-write", uid: uid, gid: gid, prepare: dirWithMode(0o775)},
		{name: "owner-only", uid: uid, gid: gid, prepare: dirWithMode(0o700)},
		{name: "setuid", uid: uid, gid: gid, prepare: dirWithMode(0o4755)},
		{name: "setgid-without-setgid-parent", uid: uid, gid: gid, prepare: dirWithMode(0o2755)},
		{name: "sticky", uid: uid, gid: gid, prepare: dirWithMode(0o1755)},
		{name: "setgid-missing-under-setgid-parent", uid: uid, gid: gid, prepare: func(t *testing.T, base string) string {
			parent := filepath.Join(base, "setgid-root")
			makeDirWithMode(t, parent, 0o2755)
			dir := filepath.Join(parent, "user")
			makeDirWithMode(t, dir, 0o755)
			return dir
		}},
		{name: "missing", uid: uid, gid: gid, prepare: func(t *testing.T, base string) string {
			return filepath.Join(base, "missing")
		}},
		{name: "regular-file", uid: uid, gid: gid, prepare: func(t *testing.T, base string) string {
			path := filepath.Join(base, "file")
			if err := os.WriteFile(path, nil, 0o755); err != nil {
				t.Fatal(err)
			}
			return path
		}},
		{name: "symlink-to-matching-dir", uid: uid, gid: gid, prepare: func(t *testing.T, base string) string {
			target := filepath.Join(base, "target")
			makeDirWithMode(t, target, 0o755)
			link := filepath.Join(base, "link")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			return link
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.prepare(t, newModeTestBase(t))
			calls := stubSharedWorkspaceCommands(t, nil)
			changed, err := ensureSharedWorkspaceDirOnController(context.Background(), path, tc.uid, tc.gid)
			if err != nil || !changed {
				t.Fatalf("changed=%v err=%v, want remediation", changed, err)
			}
			if want := remediationCalls(path, tc.uid, tc.gid); !reflect.DeepEqual(*calls, want) {
				t.Fatalf("calls=%+v\nwant %+v", *calls, want)
			}
		})
	}
}

func dirWithMode(mode uint32) func(t *testing.T, base string) string {
	return func(t *testing.T, base string) string {
		dir := filepath.Join(base, "dir")
		makeDirWithMode(t, dir, mode)
		return dir
	}
}

func TestEnsureSharedWorkspaceDirReportsCommandFailure(t *testing.T) {
	dir := filepath.Join(newModeTestBase(t), "missing")
	calls := stubSharedWorkspaceCommands(t, func(call sharedWorkspaceCall) error {
		if call.name == "chown" {
			return errors.New("chown denied")
		}
		return nil
	})
	changed, err := ensureSharedWorkspaceDirOnController(context.Background(), dir, 30001, 30001)
	if err == nil || changed {
		t.Fatalf("changed=%v err=%v, want the chown error", changed, err)
	}
	if len(*calls) != 2 {
		t.Fatalf("calls=%+v, want install then chown only", *calls)
	}
}

func TestEnsureSharedWorkspaceDirRejectsInvalidPath(t *testing.T) {
	calls := stubSharedWorkspaceCommands(t, nil)
	for _, path := range []string{"", "  ", ".", "/", "//"} {
		if _, err := ensureSharedWorkspaceDirOnController(context.Background(), path, 30001, 30001); err == nil {
			t.Fatalf("%q: want an invalid path error", path)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("invalid paths ran privileged commands: %+v", *calls)
	}
}

func newSharedWorkspaceTestServer(t *testing.T, nodes ...string) (*Server, string, string) {
	t.Helper()
	root := t.TempDir()
	nodeRoot := filepath.Join(root, "nodes")
	clusterRoot := filepath.Join(root, "cluster")
	dirs := []string{nodeRoot, clusterRoot}
	for _, node := range nodes {
		dirs = append(dirs, filepath.Join(nodeRoot, node))
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{cfg: Config{SharedNodeRoot: nodeRoot, SharedClusterRoot: clusterRoot}}, nodeRoot, clusterRoot
}

func countCalls(calls []sharedWorkspaceCall, name string) map[string]int {
	out := make(map[string]int)
	for _, call := range calls {
		if call.name == name {
			out[call.path()]++
		}
	}
	return out
}

func TestCompensateSharedWorkspaceDirsDedupesClusterDirs(t *testing.T) {
	s, nodeRoot, clusterRoot := newSharedWorkspaceTestServer(t, "n1", "n2", "n3")
	rows := []UserNodeAccount{
		{NodeID: "n1", BillingUsername: "alice"},
		{NodeID: "n2", BillingUsername: " alice "},
		{NodeID: "n1", BillingUsername: "bob"},
		{NodeID: "n3", BillingUsername: "alice"},
		{NodeID: "n2", BillingUsername: "bob"},
	}
	uids := map[string]int{"alice": 30001, "bob": 30002}
	// The stub creates nothing, so every directory still mismatches when it is checked.
	calls := stubSharedWorkspaceCommands(t, nil)

	got := s.compensateSharedWorkspaceDirs(context.Background(), rows, func(_ context.Context, billing string) (int, error) {
		return uids[billing], nil
	})

	installs := countCalls(*calls, "install")
	for _, nodeDir := range []string{"n1/alice", "n2/alice", "n1/bob", "n3/alice", "n2/bob"} {
		if n := installs[filepath.Join(nodeRoot, nodeDir)]; n != 1 {
			t.Fatalf("node dir %s installed %d times, want 1", nodeDir, n)
		}
	}
	for _, user := range []string{"alice", "bob"} {
		if n := installs[filepath.Join(clusterRoot, user)]; n != 1 {
			t.Fatalf("cluster dir %s installed %d times, want 1", user, n)
		}
	}
	if len(*calls) != 7*3 {
		t.Fatalf("got %d privileged calls, want 21 (5 node dirs + 2 cluster dirs)", len(*calls))
	}
	want := sharedWorkspaceCompensation{confirmed: 5, changedDirs: 7, reusedCluster: 3}
	if got != want {
		t.Fatalf("summary=%+v, want %+v", got, want)
	}
}

func TestCompensateSharedWorkspaceDirsRetriesClusterDirAfterFailure(t *testing.T) {
	s, nodeRoot, clusterRoot := newSharedWorkspaceTestServer(t, "n1", "n2", "n3")
	rows := []UserNodeAccount{
		{NodeID: "n1", BillingUsername: "alice"},
		{NodeID: "n2", BillingUsername: "alice"},
		{NodeID: "n3", BillingUsername: "alice"},
	}
	clusterAlice := filepath.Join(clusterRoot, "alice")
	failed := false
	calls := stubSharedWorkspaceCommands(t, func(call sharedWorkspaceCall) error {
		if call.name == "chmod" && call.path() == clusterAlice && !failed {
			failed = true
			return errors.New("chmod failed once")
		}
		return nil
	})

	got := s.compensateSharedWorkspaceDirs(context.Background(), rows, func(context.Context, string) (int, error) {
		return 30001, nil
	})

	installs := countCalls(*calls, "install")
	for _, node := range []string{"n1", "n2", "n3"} {
		if n := installs[filepath.Join(nodeRoot, node, "alice")]; n != 1 {
			t.Fatalf("node dir %s/alice installed %d times, want 1", node, n)
		}
	}
	// Failed on the first mapping, retried and confirmed on the second, reused on the third.
	if n := installs[clusterAlice]; n != 2 {
		t.Fatalf("cluster dir installed %d times, want 2", n)
	}
	want := sharedWorkspaceCompensation{confirmed: 2, changedDirs: 4, reusedCluster: 1, failed: 1}
	if got != want {
		t.Fatalf("summary=%+v, want %+v", got, want)
	}
}

func TestEnsureSharedWorkspaceDirPairKeysClusterDirByPathUIDAndGID(t *testing.T) {
	s, _, clusterRoot := newSharedWorkspaceTestServer(t, "n1", "n2", "n3")
	calls := stubSharedWorkspaceCommands(t, nil)
	confirmed := make(map[sharedWorkspaceDirKey]struct{})
	steps := []struct {
		node   string
		user   string
		uid    int
		reused bool
	}{
		{node: "n1", user: "alice", uid: 30001, reused: false},
		{node: "n2", user: "alice", uid: 30009, reused: false}, // same path, different UID/GID
		{node: "n3", user: "alice", uid: 30001, reused: true},
		{node: "n3", user: "alice", uid: 30009, reused: true},
	}
	for _, step := range steps {
		res, err := s.ensureSharedWorkspaceDirPair(context.Background(), step.node, step.user, step.uid, confirmed)
		if err != nil {
			t.Fatal(err)
		}
		if res.clusterReused != step.reused || !res.nodeChanged {
			t.Fatalf("%+v: result=%+v", step, res)
		}
	}
	want := map[sharedWorkspaceDirKey]struct{}{
		{path: filepath.Join(clusterRoot, "alice"), uid: 30001, gid: 30001}: {},
		{path: filepath.Join(clusterRoot, "alice"), uid: 30009, gid: 30009}: {},
	}
	if !reflect.DeepEqual(confirmed, want) {
		t.Fatalf("confirmed=%+v, want %+v", confirmed, want)
	}
	if n := countCalls(*calls, "install")[filepath.Join(clusterRoot, "alice")]; n != 2 {
		t.Fatalf("cluster dir installed %d times, want once per UID", n)
	}
}

func TestCompensateSharedWorkspaceDirsRunsNoCommandsWhenEverythingIsInPlace(t *testing.T) {
	uid := os.Getuid()
	if os.Getgid() != uid {
		t.Skip("platform accounts use uid == gid; this user's primary gid differs from its uid")
	}
	root := t.TempDir()
	nodeRoot := filepath.Join(root, "nodes")
	makeDirWithMode(t, nodeRoot, 0o755)
	clusterRoot := filepath.Join(root, "cluster")
	makeDirWithMode(t, clusterRoot, 0o2755) // a setgid shared_cluster_root, as on many NFS exports
	rows := make([]UserNodeAccount, 0, 4)
	for _, node := range []string{"n1", "n2"} {
		nodeBase := filepath.Join(nodeRoot, node)
		makeDirWithMode(t, nodeBase, 0o1755)
		for _, user := range []string{"alice", "bob"} {
			makeDirWithMode(t, filepath.Join(nodeBase, user), 0o755)
			rows = append(rows, UserNodeAccount{NodeID: node, BillingUsername: user})
		}
	}
	for _, user := range []string{"alice", "bob"} {
		makeDirWithMode(t, filepath.Join(clusterRoot, user), 0o2755)
	}
	s := &Server{cfg: Config{SharedNodeRoot: nodeRoot, SharedClusterRoot: clusterRoot}}
	calls := stubSharedWorkspaceCommands(t, nil)

	got := s.compensateSharedWorkspaceDirs(context.Background(), rows, func(context.Context, string) (int, error) {
		return uid, nil
	})

	if len(*calls) != 0 {
		t.Fatalf("directories already in place ran privileged commands: %+v", *calls)
	}
	want := sharedWorkspaceCompensation{confirmed: 4, reusedCluster: 2}
	if got != want {
		t.Fatalf("summary=%+v, want %+v", got, want)
	}
}

func TestCompensateSharedWorkspaceDirsSkipsRowsWithoutIdentity(t *testing.T) {
	s, _, _ := newSharedWorkspaceTestServer(t, "n1")
	calls := stubSharedWorkspaceCommands(t, nil)
	rows := []UserNodeAccount{
		{NodeID: "", BillingUsername: "alice"},
		{NodeID: "n1", BillingUsername: " "},
		{NodeID: "n1", BillingUsername: "no-uid"},
		{NodeID: "n1", BillingUsername: "broken"},
	}
	got := s.compensateSharedWorkspaceDirs(context.Background(), rows, func(_ context.Context, billing string) (int, error) {
		if billing == "broken" {
			return 0, errors.New("lookup failed")
		}
		return 0, nil
	})
	if len(*calls) != 0 {
		t.Fatalf("rows without a usable identity ran privileged commands: %+v", *calls)
	}
	if want := (sharedWorkspaceCompensation{failed: 1}); got != want {
		t.Fatalf("summary=%+v, want %+v", got, want)
	}
}

func TestCompensateSharedWorkspaceDirsLooksUpEachUIDOnce(t *testing.T) {
	s, _, _ := newSharedWorkspaceTestServer(t, "n1", "n2", "n3")
	rows := []UserNodeAccount{
		{NodeID: "n1", BillingUsername: "alice"},
		{NodeID: "n2", BillingUsername: " alice "},
		{NodeID: "n1", BillingUsername: "bob"},
		{NodeID: "n3", BillingUsername: "alice"},
		{NodeID: "n2", BillingUsername: "bob"},
		{NodeID: "n3", BillingUsername: "nouid"},
		{NodeID: "n1", BillingUsername: "nouid"},
	}
	stubSharedWorkspaceCommands(t, nil)
	lookups := map[string]int{}
	got := s.compensateSharedWorkspaceDirs(context.Background(), rows, func(_ context.Context, billing string) (int, error) {
		lookups[billing]++
		return map[string]int{"alice": 30001, "bob": 30002}[billing], nil
	})
	want := map[string]int{"alice": 1, "bob": 1, "nouid": 1}
	if fmt.Sprint(lookups) != fmt.Sprint(want) {
		t.Fatalf("uid lookups=%v, want %v", lookups, want)
	}
	if got.confirmed != 5 || got.failed != 0 {
		t.Fatalf("summary=%+v, want 5 confirmed and no failures", got)
	}
}

func TestCompensateSharedWorkspaceDirsRetriesFailedUIDLookup(t *testing.T) {
	s, _, _ := newSharedWorkspaceTestServer(t, "n1", "n2", "n3")
	rows := []UserNodeAccount{
		{NodeID: "n1", BillingUsername: "alice"},
		{NodeID: "n2", BillingUsername: "alice"},
		{NodeID: "n3", BillingUsername: "alice"},
	}
	stubSharedWorkspaceCommands(t, nil)
	calls := 0
	got := s.compensateSharedWorkspaceDirs(context.Background(), rows, func(context.Context, string) (int, error) {
		calls++
		if calls == 1 {
			return 0, errors.New("lock timeout")
		}
		return 30001, nil
	})
	// 第一次失败不缓存，第二条映射重试成功后缓存，第三条映射直接复用。
	if calls != 2 {
		t.Fatalf("uid lookups=%d, want 2", calls)
	}
	if got.confirmed != 2 || got.failed != 1 {
		t.Fatalf("summary=%+v, want 2 confirmed and 1 failed", got)
	}
}
