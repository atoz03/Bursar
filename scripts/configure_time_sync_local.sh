#!/usr/bin/env bash
# 节点时间同步：沿用节点上正在运行的守护进程（chrony / systemd-timesyncd / ntpd），把 TIME_SYNC_SERVER 设为时间源，
# 全程平滑校正（slew），不让运行中的节点时钟跳变。计算节点上由 install_agent_local.sh TIME_SYNC_ONLY=1 以 root 调用；
# 也可在有 sudo 的机器上直接 sudo bash scripts/configure_time_sync_local.sh。
#
# 参数（环境变量或 KEY=VALUE 参数）：
#   TIME_SYNC_ACTION=check|prepare|apply|rollback|serve-local   默认 check（只读）
#   TIME_SYNC_SERVER=<时间源地址>                               必填（serve-local/rollback 除外，默认探测 127.0.0.1）
#   TIME_SYNC_BACKUP_DIR=/var/backups/gpu-time-sync
#   TIME_SYNC_WAIT_SECONDS=180                                  apply 后等待确认同步的最长时间
#   TIME_SYNC_DENY="<IP或子网> ..."                              仅 serve-local：不向这些客户端提供时间
#
# check       输出守护进程、同步状态、到时间源的偏差与时间源状态，不做改动。
# prepare     让 apply 不会触发跳变：
#             - chrony：运行时关闭自动跳变（chronyc makestep 1 0；chronyd 重启后恢复配置文件里的 makestep）；
#             - timesyncd（偏差 ≥0.4 秒会直接跳变）/ ntpd（≥0.128 秒会跳变）：偏差超过安全阈值时调用 adjtime()，
#               由内核以 500ppm（每秒 0.5 毫秒）平滑追赶，并给出预计完成时间；完成后再 check/prepare 直到偏差足够小。
# apply       时间源可用（有应答、stratum 1..15、未处于未同步状态）、偏差在阈值内且没有未完成的 adjtime 时，
#             备份后写入配置并开始同步，等待确认；否则不改配置，只报告。
# rollback    恢复最近一次 apply 的备份，并让守护进程重新加载。
# serve-local 仅用于时间源服务器（通常是控制节点）：chrony 在没有上游时仍以 stratum 10 对内网提供时间（local stratum 10），
#             写入 /etc/chrony/conf.d/gpuops-server.conf 并在运行时生效，不重启 chronyd、不调整本机时钟。
#             TIME_SYNC_DENY 中的客户端（例如无法先做 prepare、可能跳变的机器）先在运行时拒绝，并一并写入该文件。
#
# 最后一行固定输出 TIME_SYNC_RESULT=... 便于批量汇总。
set -euo pipefail

while (($# > 0)); do
  case "$1" in
    *=*)
      k="${1%%=*}"; v="${1#*=}"
      [[ "${k}" =~ ^TIME_SYNC_[A-Z_]+$ ]] || { echo "未知参数：$1" >&2; exit 2; }
      printf -v "${k}" '%s' "${v}"
      ;;
    *) echo "未知参数：$1" >&2; exit 2 ;;
  esac
  shift
done

ACTION="${TIME_SYNC_ACTION:-check}"
DENY_LIST="${TIME_SYNC_DENY:-}"
SERVER="${TIME_SYNC_SERVER:-}"
BACKUP_DIR="${TIME_SYNC_BACKUP_DIR:-/var/backups/gpu-time-sync}"
WAIT_SECONDS="${TIME_SYNC_WAIT_SECONDS:-180}"
CHRONY_SOURCES_FILE="/etc/chrony/sources.d/gpuops.sources"
CHRONY_SERVER_CONF="/etc/chrony/conf.d/gpuops-server.conf"
TIMESYNCD_DROPIN="/etc/systemd/timesyncd.conf.d/gpuops.conf"
NTP_CONF="/etc/ntp.conf"
NTP_MARK="# gpuops time source"

# 各守护进程在 apply 前要求的最大偏差（秒），均低于其跳变阈值并留有余量。
TIMESYNCD_MAX_OFFSET="0.25"
NTPD_MAX_OFFSET="0.08"

if [[ -z "${SERVER}" ]]; then
  case "${ACTION}" in
    serve-local|rollback) SERVER="127.0.0.1" ;;
    *) echo "请设置 TIME_SYNC_SERVER（时间源地址）" >&2; exit 2 ;;
  esac
fi
[[ "${SERVER}" =~ ^[0-9A-Za-z.:-]+$ ]] || { echo "TIME_SYNC_SERVER 不合法：${SERVER}" >&2; exit 2; }
for d in ${DENY_LIST}; do
  [[ "${d}" =~ ^[0-9a-fA-F.:/]+$ ]] || { echo "TIME_SYNC_DENY 含不合法的地址：${d}" >&2; exit 2; }
done
if [[ "${ACTION}" != "check" && "$(id -u)" -ne 0 ]]; then
  echo "TIME_SYNC_ACTION=${ACTION} 需要 root" >&2
  exit 2
fi

HOST="$(hostname)"
result() {
  echo "TIME_SYNC_RESULT=$1 host=${HOST} daemon=${DAEMON:-none} server=${SERVER} ${2:-}"
}

detect_daemon() {
  if systemctl is-active -q chrony 2>/dev/null || systemctl is-active -q chronyd 2>/dev/null; then
    echo chrony
  elif systemctl is-active -q systemd-timesyncd 2>/dev/null; then
    echo timesyncd
  elif systemctl is-active -q ntp 2>/dev/null || systemctl is-active -q ntpd 2>/dev/null; then
    echo ntpd
  elif systemctl is-active -q ntpsec 2>/dev/null; then
    echo ntpsec
  else
    echo none
  fi
}

# 输出：offset=<server-local 秒> rtt_ms=<> stratum=<> leap=<>；无应答时输出 no_reply
probe_server() {
  python3 -I - "${SERVER}" <<'PY'
import socket, struct, sys, time
NTP_EPOCH = 2208988800
host = sys.argv[1]
def query(addr):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.settimeout(2.0)
    try:
        t1 = time.time()
        s.sendto(b"\x23" + 47 * b"\0", (addr, 123))
        data, _ = s.recvfrom(512)
        t4 = time.time()
    except Exception:
        return None
    finally:
        s.close()
    if len(data) < 48:
        return None
    def ts(off):
        sec, frac = struct.unpack("!II", data[off:off + 8])
        return sec - NTP_EPOCH + frac / 2**32
    t2, t3 = ts(32), ts(40)
    return (((t2 - t1) + (t3 - t4)) / 2, (t4 - t1) - (t3 - t2), data[1], data[0] >> 6)
try:
    addr = socket.getaddrinfo(host, 123, socket.AF_INET, socket.SOCK_DGRAM)[0][4][0]
except Exception:
    print("no_reply"); sys.exit(0)
res = [r for r in (query(addr) for _ in range(5)) if r]
if not res:
    print("no_reply"); sys.exit(0)
best = min(res, key=lambda r: r[1])
print(f"offset={best[0]:+.4f} rtt_ms={best[1]*1000:.1f} stratum={best[2]} leap={best[3]}")
PY
}

# 让内核以 adjtime() 平滑追赶 offset 秒（正数表示本机慢、需要加快）。
kernel_slew() {
  python3 -I - "$1" <<'PY'
import ctypes, ctypes.util, sys
class timeval(ctypes.Structure):
    _fields_ = [("tv_sec", ctypes.c_long), ("tv_usec", ctypes.c_long)]
off = float(sys.argv[1])
usec = int(round(off * 1e6))
delta = timeval(int(usec / 1_000_000), usec - int(usec / 1_000_000) * 1_000_000)
old = timeval()
libc = ctypes.CDLL(ctypes.util.find_library("c"), use_errno=True)
if libc.adjtime(ctypes.byref(delta), ctypes.byref(old)) != 0:
    raise SystemExit(f"adjtime failed: errno={ctypes.get_errno()}")
print(f"adjtime={off:+.4f}s previous_outstanding={old.tv_sec + old.tv_usec / 1e6:+.4f}s")
PY
}

# 读取内核里尚未完成的 adjtime() 校正量（秒），不做改动。
outstanding_slew() {
  python3 -I - <<'PY'
import ctypes, ctypes.util
class timeval(ctypes.Structure):
    _fields_ = [("tv_sec", ctypes.c_long), ("tv_usec", ctypes.c_long)]
old = timeval()
libc = ctypes.CDLL(ctypes.util.find_library("c"), use_errno=True)
if libc.adjtime(None, ctypes.byref(old)) != 0:
    raise SystemExit(f"adjtime failed: errno={ctypes.get_errno()}")
print(f"{old.tv_sec + old.tv_usec / 1e6:+.4f}")
PY
}

field() { sed -n "s/.*\\b$1=\\([^ ]*\\).*/\\1/p" <<<"$2"; }
abs_gt() { awk -v a="$1" -v b="$2" 'BEGIN{ if (a < 0) a = -a; exit !(a > b) }'; }

server_usable() {
  local p="$1" st lp
  [[ "${p}" != "no_reply" ]] || return 1
  st="$(field stratum "${p}")"; lp="$(field leap "${p}")"
  [[ "${st}" =~ ^[0-9]+$ ]] && (( st >= 1 && st <= 15 )) && [[ "${lp}" != "3" ]]
}

chrony_has_server() {
  # 配置里（含 conf.d 与 sources.d）是否已有该时间源
  grep -R -h -E "^[[:space:]]*(server|pool|peer)[[:space:]]+${SERVER//./\\.}([[:space:]]|$)" \
    /etc/chrony/chrony.conf /etc/chrony/conf.d /etc/chrony/sources.d 2>/dev/null | grep -q .
}

chrony_synced_to_server() {
  chronyc -n sources 2>/dev/null | grep -E "^\^\*[[:space:]]+${SERVER//./\\.}[[:space:]]" -q
}

backup_files() {
  local stamp dir f
  stamp="$(date -u '+%Y%m%dT%H%M%SZ')"
  dir="${BACKUP_DIR}/${stamp}"
  install -d -m 0700 "${dir}"
  for f in "$@"; do
    if [[ -e "${f}" ]]; then
      mkdir -p "${dir}$(dirname "${f}")"
      cp -a "${f}" "${dir}${f}"
    else
      mkdir -p "${dir}$(dirname "${f}")"
      : > "${dir}${f}.absent"
    fi
  done
  echo "${dir}"
}

status_line() {
  local p="$1"
  echo "ntp_synchronized=$(timedatectl show -p NTPSynchronized --value 2>/dev/null || echo unknown) probe=[${p}]"
}

DAEMON="$(detect_daemon)"
PROBE="$(probe_server)"
echo "host=${HOST} daemon=${DAEMON} action=${ACTION} $(status_line "${PROBE}")"

case "${ACTION}" in
  check)
    case "${DAEMON}" in
      chrony)
        echo "chrony_has_server=$(chrony_has_server && echo yes || echo no) synced_to_server=$(chrony_synced_to_server && echo yes || echo no)"
        chronyc -n tracking 2>/dev/null | grep -E 'Reference ID|Stratum|System time|Leap status' | sed 's/^/  /' || true
        ;;
      timesyncd)
        echo "timesyncd_dropin=$([[ -f "${TIMESYNCD_DROPIN}" ]] && echo yes || echo no)"
        timedatectl timesync-status 2>/dev/null | grep -E 'Server|Stratum|Offset|Leap' | sed 's/^/  /' || true
        ;;
      ntpd)
        echo "ntp_conf_has_server=$(grep -qE "^[[:space:]]*server[[:space:]]+${SERVER//./\\.}([[:space:]]|$)" "${NTP_CONF}" 2>/dev/null && echo yes || echo no)"
        ;;
    esac
    if server_usable "${PROBE}"; then
      result "ok" "server_usable=yes offset=$(field offset "${PROBE}") outstanding_slew=$(outstanding_slew 2>/dev/null || echo unknown)"
    else
      result "server_unusable" "probe=[${PROBE}]"
    fi
    ;;

  prepare)
    if [[ "${PROBE}" == "no_reply" ]]; then
      result "server_unreachable"
      exit 0
    fi
    offset="$(field offset "${PROBE}")"
    case "${DAEMON}" in
      chrony)
        chronyc makestep 1 0 >/dev/null
        result "prepared" "offset=${offset} note=chrony_auto_step_disabled_until_restart"
        ;;
      timesyncd|ntpd)
        limit="${TIMESYNCD_MAX_OFFSET}"
        [[ "${DAEMON}" == "ntpd" ]] && limit="${NTPD_MAX_OFFSET}"
        if abs_gt "${offset}" "${limit}"; then
          slew_out="$(kernel_slew "${offset}")"
          eta="$(awk -v o="${offset}" 'BEGIN{ if (o < 0) o = -o; printf "%d", o / 0.0005 + 1 }')"
          result "slewing" "offset=${offset} limit=${limit} eta_seconds=${eta} ${slew_out}"
        else
          result "prepared" "offset=${offset} limit=${limit}"
        fi
        ;;
      *)
        result "no_supported_daemon"
        ;;
    esac
    ;;

  apply)
    if ! server_usable "${PROBE}"; then
      result "server_unusable" "probe=[${PROBE}] note=config_not_changed"
      exit 0
    fi
    offset="$(field offset "${PROBE}")"
    case "${DAEMON}" in
      chrony)
        # 先确保运行时不会自动跳变，再加时间源。
        chronyc makestep 1 0 >/dev/null
        if ! chrony_has_server; then
          if ! grep -qE '^[[:space:]]*sourcedir[[:space:]]+/etc/chrony/sources.d' /etc/chrony/chrony.conf 2>/dev/null; then
            result "manual_needed" "reason=chrony_without_sources.d"
            exit 0
          fi
          bk="$(backup_files "${CHRONY_SOURCES_FILE}")"
          printf '%s\n' "# gpuops：控制节点时间源（由 configure_time_sync_local.sh 写入，备份 ${bk}）" \
            "server ${SERVER} iburst prefer" > "${CHRONY_SOURCES_FILE}"
          chronyc reload sources >/dev/null
          echo "已写入 ${CHRONY_SOURCES_FILE}（备份 ${bk}）"
        fi
        chronyc burst 4/8 "${SERVER}" >/dev/null 2>&1 || true
        for _ in $(seq 1 "${WAIT_SECONDS}"); do
          chrony_synced_to_server && break
          sleep 1
        done
        if chrony_synced_to_server; then
          result "synced" "offset_before=${offset} $(chronyc -n tracking 2>/dev/null | awk -F': ' '/System time/{gsub(/ /,"_",$2); print "system_time=" $2}')"
        else
          result "pending" "offset_before=${offset} note=chrony_not_yet_selected_server"
        fi
        ;;
      timesyncd)
        pending_slew="$(outstanding_slew)"
        if abs_gt "${pending_slew}" "0.005"; then
          result "slew_in_progress" "offset=${offset} outstanding=${pending_slew} note=config_not_changed"
          exit 0
        fi
        if abs_gt "${offset}" "${TIMESYNCD_MAX_OFFSET}"; then
          result "offset_too_large" "offset=${offset} limit=${TIMESYNCD_MAX_OFFSET} note=run_prepare_and_wait"
          exit 0
        fi
        bk="$(backup_files "${TIMESYNCD_DROPIN}")"
        install -d -m 0755 "$(dirname "${TIMESYNCD_DROPIN}")"
        printf '%s\n' "# gpuops：控制节点时间源（由 configure_time_sync_local.sh 写入，备份 ${bk}）" \
          "[Time]" "NTP=${SERVER}" > "${TIMESYNCD_DROPIN}"
        systemctl restart systemd-timesyncd
        for _ in $(seq 1 "${WAIT_SECONDS}"); do
          [[ "$(timedatectl show -p NTPSynchronized --value 2>/dev/null)" == "yes" ]] && break
          sleep 1
        done
        if [[ "$(timedatectl show -p NTPSynchronized --value 2>/dev/null)" == "yes" ]]; then
          result "synced" "offset_before=${offset} backup=${bk}"
        else
          result "pending" "offset_before=${offset} backup=${bk}"
        fi
        ;;
      ntpd)
        pending_slew="$(outstanding_slew)"
        if abs_gt "${pending_slew}" "0.005"; then
          result "slew_in_progress" "offset=${offset} outstanding=${pending_slew} note=config_not_changed"
          exit 0
        fi
        if abs_gt "${offset}" "${NTPD_MAX_OFFSET}"; then
          result "offset_too_large" "offset=${offset} limit=${NTPD_MAX_OFFSET} note=run_prepare_and_wait"
          exit 0
        fi
        bk="$(backup_files "${NTP_CONF}")"
        if ! grep -qE "^[[:space:]]*server[[:space:]]+${SERVER//./\\.}([[:space:]]|$)" "${NTP_CONF}"; then
          printf '\n%s\nserver %s iburst prefer\n' "${NTP_MARK}（备份 ${bk}）" "${SERVER}" >> "${NTP_CONF}"
        fi
        systemctl restart ntp 2>/dev/null || systemctl restart ntpd
        for _ in $(seq 1 "${WAIT_SECONDS}"); do
          ntpq -pn 2>/dev/null | grep -qE "^\*${SERVER//./\\.}[[:space:]]" && break
          sleep 2
        done
        if ntpq -pn 2>/dev/null | grep -qE "^\*${SERVER//./\\.}[[:space:]]"; then
          result "synced" "offset_before=${offset} backup=${bk}"
        else
          result "pending" "offset_before=${offset} backup=${bk} note=ntpd_needs_a_few_polls"
        fi
        ;;
      *)
        result "no_supported_daemon"
        ;;
    esac
    ;;

  rollback)
    last="$(ls -1d "${BACKUP_DIR}"/*/ 2>/dev/null | sort | tail -n 1)"
    [[ -n "${last}" ]] || { result "no_backup"; exit 0; }
    last="${last%/}"
    while IFS= read -r f; do
      rel="${f#"${last}"}"
      if [[ "${rel}" == *.absent ]]; then
        rm -f -- "${rel%.absent}"
      else
        cp -a -- "${f}" "${rel}"
      fi
    done < <(find "${last}" -type f)
    case "${DAEMON}" in
      chrony) chronyc reload sources >/dev/null 2>&1 || true ;;
      timesyncd) systemctl restart systemd-timesyncd ;;
      ntpd) systemctl restart ntp 2>/dev/null || systemctl restart ntpd ;;
    esac
    result "rolled_back" "from=${last}"
    ;;

  serve-local)
    [[ "${DAEMON}" == "chrony" ]] || { result "no_chrony"; exit 0; }
    # 先在运行时拒绝不应同步的客户端，再开始提供时间；两者都写入配置，chronyd 重启后保持一致。
    for d in ${DENY_LIST}; do
      chronyc deny "${d}" >/dev/null
    done
    need_local=0
    grep -qE '^[[:space:]]*local[[:space:]]' "${CHRONY_SERVER_CONF}" 2>/dev/null || need_local=1
    missing_deny=()
    for d in ${DENY_LIST}; do
      grep -qE "^[[:space:]]*deny[[:space:]]+${d//./\\.}([[:space:]]|$)" "${CHRONY_SERVER_CONF}" 2>/dev/null || missing_deny+=("${d}")
    done
    if (( need_local == 1 || ${#missing_deny[@]} > 0 )); then
      bk="$(backup_files "${CHRONY_SERVER_CONF}")"
      for d in "${missing_deny[@]}"; do
        printf '%s\n' "# 不向该客户端提供时间（gpuops，备份 ${bk}）" "deny ${d}" >> "${CHRONY_SERVER_CONF}"
      done
      if (( need_local == 1 )); then
        printf '%s\n' "# 没有可用上游时仍以 stratum 10 对内网提供时间（gpuops，备份 ${bk}）" "local stratum 10" >> "${CHRONY_SERVER_CONF}"
      fi
      echo "已写入 ${CHRONY_SERVER_CONF}（备份 ${bk}）"
    fi
    chronyc local stratum 10 >/dev/null
    result "serving" "$(chronyc -n tracking 2>/dev/null | awk -F': ' '/Stratum|Leap status/{gsub(/ /,"_",$2); printf "%s=%s ", ($1 ~ /Stratum/ ? "stratum" : "leap"), $2}')"
    ;;

  *)
    echo "未知 TIME_SYNC_ACTION：${ACTION}" >&2
    exit 2
    ;;
esac
