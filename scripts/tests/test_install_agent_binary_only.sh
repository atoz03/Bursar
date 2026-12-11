#!/usr/bin/env bash
# 本地验证 install_agent_local.sh 的 AGENT_BINARY_ONLY / ROLLBACK_AGENT_BACKUP 模式。
# 不需要 root：在 unshare -r 的用户命名空间里运行脚本副本，路径改到临时目录，
# systemctl/journalctl 用桩脚本模拟（服务进程是真实的 ELF，便于核对 /proc/<pid>/exe 的 sha256）。
# 依赖：go、unshare（允许非特权用户命名空间）。缺少时跳过。
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
if [[ "${_IN_TEST_USERNS:-}" != "1" ]]; then
  if ! command -v go >/dev/null 2>&1 || ! unshare -r true 2>/dev/null; then
    echo "SKIP: 需要 go 与非特权 unshare -r"
    exit 0
  fi
  # 整个测试在同一个用户命名空间里跑（读取 /proc/<pid>/exe 需要与服务进程同一命名空间）。
  exec env _IN_TEST_USERNS=1 unshare -r /bin/bash "${BASH_SOURCE[0]}" "$@"
fi

WORK="$(mktemp -d)"
cleanup() {
  if [[ -f "${WORK}/svc.pid" ]]; then
    kill "$(cat "${WORK}/svc.pid")" 2>/dev/null || true
  fi
  rm -rf "${WORK}"
}
trap cleanup EXIT

mkdir -p "${WORK}/bin" "${WORK}/usr-local-bin" "${WORK}/backups" "${WORK}/src" "${WORK}/payload"

# 假 agent：-version 输出标签；crash 变体启动后立即退出。
cat > "${WORK}/src/main.go" <<'GO'
package main

import (
	"fmt"
	"os"
	"time"
)

var label = "v0.0"
var crash = "no"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-version" {
		fmt.Println(label)
		return
	}
	if crash == "yes" {
		os.Exit(1)
	}
	time.Sleep(time.Hour)
}
GO
( cd "${WORK}/src" && cat > go.mod <<'MOD'
module fakeagent

go 1.21
MOD
  GOFLAGS='' GOWORK=off go build -o "${WORK}/payload/old" -ldflags "-X main.label=v3.1+old" . \
  && GOFLAGS='' GOWORK=off go build -o "${WORK}/payload/new" -ldflags "-X main.label=v3.1+new" . \
  && GOFLAGS='' GOWORK=off go build -o "${WORK}/payload/crash" -ldflags "-X main.label=v3.1+crash -X main.crash=yes" . )

# systemctl / journalctl 桩：用 pid 文件模拟 gpu-node-agent 服务。
cat > "${WORK}/bin/systemctl" <<SH
#!/usr/bin/env bash
pidf="${WORK}/svc.pid"
bin="${WORK}/usr-local-bin/node-agent"
alive() { [[ -f "\${pidf}" ]] && kill -0 "\$(cat "\${pidf}")" 2>/dev/null; }
case "\$1" in
  cat) exit 0 ;;
  restart)
    if [[ -f "\${pidf}" ]]; then kill "\$(cat "\${pidf}")" 2>/dev/null || true; sleep 0.2; fi
    "\${bin}" >/dev/null 2>&1 &
    echo \$! > "\${pidf}"
    echo "\$(date +%s) 启动：version=\$(env -i "\${bin}" -version 2>/dev/null | head -n1) session=x" >> "${WORK}/journal.log"
    exit 0 ;;
  show)
    prop="\$3"
    case "\${prop}" in
      ActiveState) if alive; then echo active; else echo failed; fi ;;
      MainPID) if alive; then cat "\${pidf}"; else echo 0; fi ;;
      NRestarts) echo 0 ;;
    esac
    exit 0 ;;
esac
exit 0
SH
cat > "${WORK}/bin/journalctl" <<SH
#!/usr/bin/env bash
cat "${WORK}/journal.log" 2>/dev/null || true
SH
chmod +x "${WORK}/bin/systemctl" "${WORK}/bin/journalctl"

# 脚本副本：把固定路径改到临时目录。
sed -e "s#^AGENT_BIN_PATH=\"/usr/local/bin/node-agent\"#AGENT_BIN_PATH=\"${WORK}/usr-local-bin/node-agent\"#" \
    -e "s#^AGENT_BACKUP_DIR=\"/var/backups/gpu-node-agent\"#AGENT_BACKUP_DIR=\"${WORK}/backups\"#" \
    -e "s#local conf=\"/etc/gpu-cluster/ssh_guard.conf\"#local conf=\"${WORK}/absent_guard.conf\"#" \
    "${ROOT_DIR}/scripts/install_agent_local.sh" > "${WORK}/install_agent_local.sh"
grep -q "AGENT_BIN_PATH=\"${WORK}" "${WORK}/install_agent_local.sh"

run_script() {
  # 不读取本机可能存在的真实 agent 配置与 unit。
  PATH="${WORK}/bin:${PATH}" /bin/bash "${WORK}/install_agent_local.sh" \
    NODE_AGENT_ENV_FILE="${WORK}/absent.env" SERVICE_NAME=gpu-node-agent-test "$@"
}
sha() { sha256sum "$1" | awk '{print $1}'; }
fail() { echo "FAIL: $*" >&2; exit 1; }

# 初始状态：旧二进制在运行。
install -m 0755 "${WORK}/payload/old" "${WORK}/usr-local-bin/node-agent"
PATH="${WORK}/bin:${PATH}" systemctl restart gpu-node-agent
old_sha="$(sha "${WORK}/payload/old")"
new_sha="$(sha "${WORK}/payload/new")"
crash_sha="$(sha "${WORK}/payload/crash")"

# 1) sha256 不符：拒绝，不动现有二进制。
if run_script AGENT_BINARY_ONLY=1 PREBUILT_AGENT_BIN="${WORK}/payload/new" PREBUILT_AGENT_SHA256="${old_sha}" >"${WORK}/out1" 2>&1; then
  fail "sha 不符时应失败"
fi
[[ "$(sha "${WORK}/usr-local-bin/node-agent")" == "${old_sha}" ]] || fail "sha 不符时不应替换"
echo "ok: sha256 mismatch rejected"

# 2) 正常替换：备份旧版、原子替换、服务以新二进制运行。
run_script AGENT_BINARY_ONLY=1 PREBUILT_AGENT_BIN="${WORK}/payload/new" PREBUILT_AGENT_SHA256="${new_sha}" >"${WORK}/out2" 2>&1 || { cat "${WORK}/out2"; fail "正常替换失败"; }
grep -q "AGENT_DEPLOY_RESULT=ok" "${WORK}/out2" || { cat "${WORK}/out2"; fail "缺少 ok 结果"; }
grep -q "label=v3.1+new" "${WORK}/out2" || { cat "${WORK}/out2"; fail "结果里的运行标签不对"; }
[[ "$(sha "${WORK}/usr-local-bin/node-agent")" == "${new_sha}" ]] || fail "未替换为新二进制"
[[ "$(sha "/proc/$(cat "${WORK}/svc.pid")/exe")" == "${new_sha}" ]] || fail "服务未运行新二进制"
backup="$(ls "${WORK}"/backups/node-agent.*."${old_sha:0:12}" | head -n 1)"
[[ -n "${backup}" && "$(sha "${backup}")" == "${old_sha}" ]] || fail "缺少旧版备份"
compgen -G "${WORK}/usr-local-bin/*staged*" >/dev/null && fail "残留暂存文件"
echo "ok: binary-only install with backup"

# 3) 重复执行：识别为已安装，不重启。
pid_before="$(cat "${WORK}/svc.pid")"
run_script AGENT_BINARY_ONLY=1 PREBUILT_AGENT_BIN="${WORK}/payload/new" PREBUILT_AGENT_SHA256="${new_sha}" >"${WORK}/out3" 2>&1 || fail "重复执行失败"
grep -q "AGENT_DEPLOY_RESULT=unchanged" "${WORK}/out3" || { cat "${WORK}/out3"; fail "重复执行应为 unchanged"; }
[[ "$(cat "${WORK}/svc.pid")" == "${pid_before}" ]] || fail "unchanged 时不应重启"
echo "ok: idempotent re-run"

# 4) 新二进制起不来：自动回滚到备份，退出码非零。
if run_script AGENT_BINARY_ONLY=1 PREBUILT_AGENT_BIN="${WORK}/payload/crash" PREBUILT_AGENT_SHA256="${crash_sha}" >"${WORK}/out4" 2>&1; then
  fail "崩溃的二进制应返回非零"
fi
grep -q "AGENT_DEPLOY_RESULT=rolled_back" "${WORK}/out4" || { cat "${WORK}/out4"; fail "应自动回滚"; }
[[ "$(sha "/proc/$(cat "${WORK}/svc.pid")/exe")" == "${new_sha}" ]] || fail "回滚后应运行替换前的二进制"
echo "ok: automatic rollback on crash"

# 5) 显式回滚到最早的备份（旧版）。
run_script ROLLBACK_AGENT_BACKUP="${backup}" >"${WORK}/out5" 2>&1 || { cat "${WORK}/out5"; fail "显式回滚失败"; }
grep -q "AGENT_DEPLOY_RESULT=rolled_back" "${WORK}/out5" || { cat "${WORK}/out5"; fail "缺少回滚结果"; }
[[ "$(sha "/proc/$(cat "${WORK}/svc.pid")/exe")" == "${old_sha}" ]] || fail "显式回滚后应运行旧版"
echo "ok: explicit rollback"

# 6) 回滚目标必须在备份目录内。
if run_script ROLLBACK_AGENT_BACKUP="${WORK}/payload/old" >"${WORK}/out6" 2>&1; then
  fail "备份目录之外的回滚目标应被拒绝"
fi
echo "ok: rollback outside backup dir rejected"

# 7) token 从标准输入读取，不出现在参数里。
printf 'stdin-token-123\n' | PATH="${WORK}/bin:${PATH}" bash -c '
  set -euo pipefail
  src="$1"
  # 只执行到读取 token 的部分：截取脚本开头到 load_existing_service_env 之前。
  head -n "$(grep -n "^load_existing_service_env\$" "$src" | head -n1 | cut -d: -f1)" "$src" | sed "\$d" > "$2"
  echo "printf \"TOKEN=%s\\n\" \"\${AGENT_TOKEN}\"" >> "$2"
  bash "$2" AGENT_TOKEN_STDIN=1 NODE_AGENT_ENV_FILE="$3" SERVICE_NAME=gpu-node-agent-test
' _ "${WORK}/install_agent_local.sh" "${WORK}/token_probe.sh" "${WORK}/absent.env" > "${WORK}/out7"
grep -qx "TOKEN=stdin-token-123" "${WORK}/out7" || { cat "${WORK}/out7"; fail "未从标准输入读到 token"; }
echo "ok: token read from stdin"

echo "PASS: install_agent_local.sh binary-only/rollback/token-stdin"
