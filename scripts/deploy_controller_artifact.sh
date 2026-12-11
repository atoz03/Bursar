#!/usr/bin/env bash
# 把 build_release_artifacts.sh 构建的 gpu-controller 与 web/dist 部署到控制节点，带备份、原子替换、健康检查与回滚。
#
# 在控制节点上以有 sudo 的账号执行；sudo 密码从终端读取（不回显）或从标准输入读取，只在内存中使用：
#   bash scripts/deploy_controller_artifact.sh --artifact <发布目录> [--expect-current-sha <sha256>] [--skip-web]
#        [--skip-db-backup] [--dry-run]
#   bash scripts/deploy_controller_artifact.sh --rollback <STAMP>
#
# 部署：
#   1. 校验发布目录（SHA256SUMS、dist-manifest.sha256、迁移清单）与线上现状（可选核对当前二进制 sha256）；
#   2. 触发一次即时数据库备份（gpuops-backup.service，失败即停止）；把当前二进制与 web/dist 的 tar 包
#      备份到 /var/backups/gpu-controller/<STAMP>/；
#   3. 二进制：复制为同目录临时文件后 rename，重启 gpu-controller，等待 /healthz；不健康则自动换回备份；
#   4. 前端：解包到 web/dist.new-<STAMP>，按清单校验、改属主后与 web/dist 换名（不保留旧版本残留的 static 文件）；
#      已打开旧页面的浏览器需刷新后才能加载新产物；
#   5. 复核：healthz、二进制 sha256、产物迁移是否全部应用、重启以来的启动补偿日志、sudo 调用数与警告/错误日志。
# 控制器启动时从 ${REPO}/database/migrations 读取迁移：部署前必须先把该检出同步到产物的提交，
# 预检会按产物的 migrations.sha256 核对，不一致则停止。
# 回滚：--rollback <STAMP> 用该次备份换回二进制与 web/dist 并重启（数据库迁移不会回退）。
set -euo pipefail

BIN="${BIN:-/usr/local/bin/gpu-controller}"
SERVICE="${SERVICE:-gpu-controller.service}"
# 控制器所在的检出目录（服务从 ${REPO}/web/dist 提供前端、从 ${REPO}/database/migrations 读取迁移）；默认为本脚本所在检出。
REPO="${REPO:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
WEB="${WEB:-${REPO}/web}"
WEB_OWNER="${WEB_OWNER:-$(stat -c '%U:%G' "${WEB}" 2>/dev/null || echo "$(id -un):$(id -gn)")}"
BACKUP_ROOT="${BACKUP_ROOT:-/var/backups/gpu-controller}"
HEALTH_URL="${HEALTH_URL:-http://127.0.0.1:8080/healthz}"
BASE_URL="${HEALTH_URL%/healthz}"
MIGRATION_DIR="${MIGRATION_DIR:-${REPO}/database/migrations}"
POSTGRES_CONTAINER="${POSTGRES_CONTAINER:-gpuops-postgres}"
POSTGRES_USER="${POSTGRES_USER:-gpuops}"
POSTGRES_DATABASE="${POSTGRES_DATABASE:-gpuops}"

ARTIFACT_DIR=""
EXPECT_CURRENT_SHA=""
SKIP_WEB=0
SKIP_DB_BACKUP=0
DRY_RUN=0
ROLLBACK_STAMP=""
BACKUP_SERVICE="${BACKUP_SERVICE:-gpuops-backup.service}"

usage() {
  sed -n '2,19p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

while (($# > 0)); do
  case "$1" in
    --artifact) ARTIFACT_DIR="${2:?}"; shift 2 ;;
    --expect-current-sha) EXPECT_CURRENT_SHA="${2:?}"; shift 2 ;;
    --skip-web) SKIP_WEB=1; shift ;;
    --skip-db-backup) SKIP_DB_BACKUP=1; shift ;;
    --dry-run) DRY_RUN=1; shift ;;
    --rollback) ROLLBACK_STAMP="${2:?}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数：$1" >&2; usage >&2; exit 2 ;;
  esac
done
if [[ -z "${ARTIFACT_DIR}" && -z "${ROLLBACK_STAMP}" ]]; then
  usage >&2
  exit 2
fi
if [[ -n "${ROLLBACK_STAMP}" && ! "${ROLLBACK_STAMP}" =~ ^[0-9]{8}T[0-9]{6}Z$ ]]; then
  echo "STAMP 格式应为 YYYYmmddTHHMMSSZ" >&2
  exit 2
fi

curl_local() { curl --noproxy '*' -fsS --max-time 3 "$@"; }

# 控制器启动的 HA 同步（ha_sync_worker.sh）与控制器在同一 cgroup，重启会把它一起终止，
# 可能留下同步了一半的备机；同步进行中时不重启。控制器每天北京时间 ha_sync_start_hour（默认 3 点）后自动同步一次。
ensure_no_ha_sync() {
  if pgrep -f 'scripts/ha_sync_worker\.sh' >/dev/null 2>&1; then
    echo "HA 同步正在运行（ha_sync_worker.sh），重启控制器会中断它；等它结束后再执行：" >&2
    pgrep -af 'scripts/ha_sync_worker\.sh' >&2 || true
    exit 2
  fi
}
sha_of() { sha256sum "$1" | awk '{print $1}'; }

wait_healthy() {
  for _ in $(seq 1 60); do
    if curl_local "${HEALTH_URL}" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  return 1
}

read_password() {
  if [[ -t 0 ]]; then
    IFS= read -r -s -p "sudo 密码：" PW
    echo
  else
    IFS= read -r PW || true
  fi
  [[ -n "${PW:-}" ]] || { echo "需要 sudo 密码（终端输入或标准输入）" >&2; exit 1; }
}
as_root() { sudo -S -p '' "$@" <<<"${PW}"; }

# 用 rename 把 new_dir 换成 web/dist，原 dist 改名为 prev_dir；两次 rename 之间只有微秒级空窗。
swap_web_dist() {
  local new_dir="$1" prev_dir="$2"
  as_root test -d "${new_dir}"
  as_root test -f "${new_dir}/index.html"
  if as_root test -e "${WEB}/dist"; then
    as_root mv -T -- "${WEB}/dist" "${prev_dir}"
  fi
  as_root mv -T -- "${new_dir}" "${WEB}/dist"
}

swap_binary_from() {
  local src="$1" want_sha="$2" tmp
  tmp="${BIN}.new.$$"
  as_root install -o root -g root -m 0755 "${src}" "${tmp}"
  if [[ "$(as_root sha256sum "${tmp}" | awk '{print $1}')" != "${want_sha}" ]]; then
    as_root rm -f -- "${tmp}"
    echo "复制后的二进制 sha256 不符" >&2
    return 1
  fi
  as_root mv -f -- "${tmp}" "${BIN}"
}

# 产物清单里的每个迁移都必须已记入 schema_migrations（控制器启动时自动执行迁移）。
verify_migrations_applied() {
  local manifest="${ARTIFACT_DIR:+${ARTIFACT_DIR}/migrations.sha256}"
  [[ -n "${manifest}" && -f "${manifest}" ]] || return 0
  local applied name missing=()
  if ! applied="$(as_root docker exec "${POSTGRES_CONTAINER}" psql -U "${POSTGRES_USER}" -d "${POSTGRES_DATABASE}" -At \
      -c 'SELECT filename FROM schema_migrations;' 2>/dev/null)"; then
    echo "迁移：无法查询 ${POSTGRES_CONTAINER} 的 schema_migrations，请人工核对"
    return 0
  fi
  while read -r _ name; do
    [[ -n "${name}" ]] || continue
    grep -qxF -- "${name}" <<<"${applied}" || missing+=("${name}")
  done < "${manifest}"
  if ((${#missing[@]} > 0)); then
    echo "迁移：警告，以下迁移尚未应用：${missing[*]}"
  else
    echo "迁移：产物中的 $(grep -c . "${manifest}") 个迁移均已应用（最新 $(tail -n 1 "${manifest}" | awk '{print $2}')）"
  fi
}

verify_after_restart() {
  local since="$1"
  echo "== 复核（自 ${since}）"
  echo "${SERVICE}: $(systemctl is-active "${SERVICE}")，自 $(systemctl show -p ActiveEnterTimestamp --value "${SERVICE}")，NRestarts=$(systemctl show -p NRestarts --value "${SERVICE}")"
  echo "版本：$("${BIN}" --version 2>/dev/null | head -n 1)"
  echo "sha256：$(sha_of "${BIN}")"
  echo "healthz：$(curl_local "${HEALTH_URL}" 2>&1 | head -c 300)"
  verify_migrations_applied
  if [[ -f "${WEB}/dist/index.html" ]]; then
    local entry served
    entry="$(grep -o 'static/index-[^"]*\.js' "${WEB}/dist/index.html" | head -n 1)"
    served="$(curl --noproxy '*' -s --max-time 5 "${BASE_URL}/" | grep -o 'static/index-[^"]*\.js' | head -n 1)"
    echo "前端入口：${entry:-无}，线上首页引用 ${served:-无}（HTTP $(curl --noproxy '*' -s -o /dev/null -w '%{http_code}' "${BASE_URL}/${entry}")）"
  fi
  for _ in $(seq 1 36); do
    as_root journalctl -u "${SERVICE}" --since "${since}" --no-pager 2>/dev/null | grep -q '启动补偿共享工作目录完成' && break
    sleep 5
  done
  as_root journalctl -u "${SERVICE}" --since "${since}" --no-pager -o cat 2>/dev/null \
    | grep -E '启动补偿共享工作目录|启动补偿已修正共享工作目录|数据库迁移' | tail -n 8 || true
  local run_user
  run_user="$(systemctl show -p User --value "${SERVICE}" 2>/dev/null || true)"
  if [[ -n "${run_user}" && "${run_user}" != "root" ]]; then
    echo "重启以来 ${run_user} 的 sudo install/chown/chmod 调用：$(as_root journalctl _COMM=sudo --since "${since}" --no-pager 2>/dev/null | grep -c -E "${run_user} : .*COMMAND=(/usr)?/bin/(install|chown|chmod) " || true)"
  fi
  local problems
  problems="$(as_root journalctl -u "${SERVICE}" --since "${since}" --no-pager -o cat 2>/dev/null | grep -i -E 'warn|error|panic|fatal|失败|错误|异常' || true)"
  echo "重启以来警告/错误日志：$(grep -c . <<<"${problems}" || true) 行"
  if [[ -n "${problems}" ]]; then
    cut -c1-200 <<<"${problems}" | sed -E 's/[0-9]+/N/g' | sort | uniq -c | sort -rn | head -n 10
  fi
}

if [[ -n "${ROLLBACK_STAMP}" ]]; then
  read_password
  as_root true || { echo "sudo 密码不正确" >&2; exit 1; }
  dir="${BACKUP_ROOT}/${ROLLBACK_STAMP}"
  as_root test -f "${dir}/gpu-controller" || { echo "没有备份：${dir}/gpu-controller" >&2; exit 2; }
  ensure_no_ha_sync
  want="$(as_root sha256sum "${dir}/gpu-controller" | awk '{print $1}')"
  swap_binary_from "${dir}/gpu-controller" "${want}"
  since="$(date '+%Y-%m-%d %H:%M:%S')"
  as_root systemctl restart "${SERVICE}"
  wait_healthy || echo "警告：回滚后 healthz 未恢复" >&2
  if as_root test -f "${dir}/web-dist.tar.gz"; then
    rb_new="${WEB}/dist.rollback-${ROLLBACK_STAMP}"
    as_root rm -rf -- "${rb_new}"
    as_root mkdir -p "${rb_new}"
    as_root tar -xzf "${dir}/web-dist.tar.gz" -C "${rb_new}" --strip-components=1 --no-same-owner
    as_root chown -R "${WEB_OWNER}" "${rb_new}"
    swap_web_dist "${rb_new}" "${WEB}/dist.replaced-$(date -u '+%Y%m%dT%H%M%SZ')"
    echo "前端已换回备份；被替换的版本留在 ${WEB}/dist.replaced-*（确认无误后可删除）"
  fi
  verify_after_restart "${since}"
  unset PW
  exit 0
fi

ARTIFACT_DIR="$(cd "${ARTIFACT_DIR}" && pwd)"
cd "${ARTIFACT_DIR}"
[[ -f gpu-controller && -f SHA256SUMS ]] || { echo "发布目录缺少 gpu-controller 或 SHA256SUMS" >&2; exit 2; }
sha256sum -c --quiet SHA256SUMS
NEW_SHA="$(sha_of gpu-controller)"
if [[ "${SKIP_WEB}" != "1" && ! -f web-dist.tar.gz ]]; then
  echo "发布目录没有 web-dist.tar.gz；若只部署二进制请加 --skip-web" >&2
  exit 2
fi
CURRENT_SHA="$(sha_of "${BIN}")"
echo "当前：${BIN} sha256=${CURRENT_SHA} 版本=$("${BIN}" --version 2>/dev/null | head -n 1)"
echo "发布：gpu-controller sha256=${NEW_SHA} 版本=$(./gpu-controller --version 2>/dev/null | head -n 1)"
[[ -f MANIFEST ]] && sed 's/^/  /' MANIFEST
if [[ -n "${EXPECT_CURRENT_SHA}" && "${CURRENT_SHA}" != "${EXPECT_CURRENT_SHA}" ]]; then
  echo "线上二进制不是预期版本（期望 ${EXPECT_CURRENT_SHA}），停止" >&2
  exit 2
fi
curl_local "${HEALTH_URL}" >/dev/null || { echo "部署前 healthz 就不正常，停止" >&2; exit 2; }
ensure_no_ha_sync
if [[ -f migrations.sha256 ]]; then
  if ! (cd "${MIGRATION_DIR}" && sha256sum -c --quiet "${ARTIFACT_DIR}/migrations.sha256"); then
    echo "控制器迁移目录 ${MIGRATION_DIR} 与产物的迁移清单不一致：先把 ${REPO} 同步到产物提交再部署" >&2
    exit 2
  fi
  echo "迁移目录与产物一致：$(grep -c . migrations.sha256) 个，最新 $(tail -n 1 migrations.sha256 | awk '{print $2}')"
else
  echo "警告：产物没有 migrations.sha256，未核对迁移目录" >&2
fi
if [[ "${SKIP_DB_BACKUP}" != "1" && "$(systemctl show -p LoadState --value "${BACKUP_SERVICE}" 2>/dev/null)" != "loaded" ]]; then
  echo "没有 ${BACKUP_SERVICE}，无法做部署前即时备份；确认已有其他备份后可加 --skip-db-backup" >&2
  exit 2
fi
if [[ "${DRY_RUN}" == "1" ]]; then
  echo "DRY_RUN：预检通过，未做任何改动"
  exit 0
fi

read_password
as_root true || { echo "sudo 密码不正确" >&2; exit 1; }
if [[ "${SKIP_DB_BACKUP}" != "1" ]]; then
  echo "== 部署前即时数据库备份（${BACKUP_SERVICE}）"
  as_root systemctl start "${BACKUP_SERVICE}" || true
  backup_result="$(systemctl show -p Result --value "${BACKUP_SERVICE}")"
  backup_exit="$(systemctl show -p ExecMainStatus --value "${BACKUP_SERVICE}")"
  if [[ "${backup_result}" != "success" || "${backup_exit}" != "0" ]]; then
    echo "即时备份失败：result=${backup_result} exit=${backup_exit}；未做任何改动" >&2
    exit 2
  fi
  echo "即时备份成功"
fi
STAMP="$(date -u '+%Y%m%dT%H%M%SZ')"
BK="${BACKUP_ROOT}/${STAMP}"
as_root install -d -o root -g root -m 0700 "${BK}"
as_root cp -a "${BIN}" "${BK}/gpu-controller"
if as_root test -d "${WEB}/dist"; then
  as_root tar -czf "${BK}/web-dist.tar.gz" -C "${WEB}" dist
fi
echo "备份：${BK}（回滚：bash $0 --rollback ${STAMP}）"

if [[ "${NEW_SHA}" == "${CURRENT_SHA}" ]]; then
  echo "二进制与线上相同，不重启控制器"
  RESTART_AT="$(date '+%Y-%m-%d %H:%M:%S')"
else
  ensure_no_ha_sync
  swap_binary_from "${ARTIFACT_DIR}/gpu-controller" "${NEW_SHA}"
  RESTART_AT="$(date '+%Y-%m-%d %H:%M:%S')"
  as_root systemctl restart "${SERVICE}"
  if ! wait_healthy; then
    echo "新控制器 60 秒内未恢复健康，自动换回备份" >&2
    as_root journalctl -u "${SERVICE}" --since "${RESTART_AT}" --no-pager -o cat 2>/dev/null | tail -n 20 >&2 || true
    swap_binary_from "${BK}/gpu-controller" "${CURRENT_SHA}"
    as_root systemctl restart "${SERVICE}"
    wait_healthy && echo "已回滚到原二进制，healthz 正常" >&2 || echo "回滚后 healthz 仍不正常，请人工处理" >&2
    exit 3
  fi
  echo "控制器已以新二进制启动：healthz 正常"
fi

if [[ "${SKIP_WEB}" != "1" ]]; then
  new_dir="${WEB}/dist.new-${STAMP}"
  as_root mkdir -p "${new_dir}"
  as_root tar -xzf "${ARTIFACT_DIR}/web-dist.tar.gz" -C "${new_dir}" --strip-components=1 --no-same-owner
  if [[ -f "${ARTIFACT_DIR}/dist-manifest.sha256" ]]; then
    (cd "${new_dir}" && as_root sha256sum -c --quiet "${ARTIFACT_DIR}/dist-manifest.sha256") \
      || { echo "前端解包后与清单不一致，未替换 web/dist" >&2; as_root rm -rf -- "${new_dir}"; exit 4; }
  fi
  as_root chown -R "${WEB_OWNER}" "${new_dir}"
  prev_dir="${WEB}/dist.prev-${STAMP}"
  swap_web_dist "${new_dir}" "${prev_dir}"
  # 旧 dist 已在备份 tar 包里；确认备份可读后再删除换名留下的过渡目录，否则保留它。
  if as_root test -d "${prev_dir}"; then
    if as_root tar -tzf "${BK}/web-dist.tar.gz" >/dev/null 2>&1; then
      as_root rm -rf -- "${prev_dir}"
      echo "前端已原子换名为新版本（旧版本在 ${BK}/web-dist.tar.gz）"
    else
      echo "警告：备份 ${BK}/web-dist.tar.gz 不可读，旧前端保留在 ${prev_dir}" >&2
    fi
  else
    echo "前端已放置为新版本（部署前没有 web/dist）"
  fi
fi

echo "部署完成：STAMP=${STAMP} RESTART_AT=${RESTART_AT}"
verify_after_restart "${RESTART_AT}"
unset PW
