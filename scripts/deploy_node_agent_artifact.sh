#!/usr/bin/env bash
# 把 build_release_artifacts.sh 构建的 node-agent 分发到计算节点，只替换二进制并重启 gpu-node-agent。
#
# 在控制节点上执行（使用 my_ssh_keys/ 中的节点私钥与映射表）：
#   bash scripts/deploy_node_agent_artifact.sh --artifact <发布目录> --nodes node-01 --dry-run   # 只预检
#   bash scripts/deploy_node_agent_artifact.sh --artifact <发布目录> --nodes node-01             # 金丝雀
#   bash scripts/deploy_node_agent_artifact.sh --artifact <发布目录> --all --exclude node-01 --parallel 4
#   bash scripts/deploy_node_agent_artifact.sh --rollback latest --nodes node-01                 # 回滚到上一版
#   bash scripts/deploy_node_agent_artifact.sh --artifact <发布目录> --nodes node-01 --time-sync check --time-server <时间源>  # 时间同步（见下）
#
# 每个节点：
#   1. 预检：sudoers 放行 install_agent_local.sh、gpu-node-agent 已安装且 active，记录 GPU 计算进程 PID；
#   2. 上传 node-agent、install_agent_local.sh、configure_time_sync_local.sh（写临时文件后 rename）；
#   3. sudo -n install_agent_local.sh AGENT_BINARY_ONLY=1：校验 sha256 → 备份到 /var/backups/gpu-node-agent →
#      原子替换 → 只重启 gpu-node-agent → 确认以新二进制稳定运行，否则自动回滚；
#   4. 复核：服务 active、运行中的二进制 sha256、NRestarts、此前的 GPU 计算进程是否都还在。
# 不传 token；不改 env/unit/sshd/PAM/防火墙/配额；不上传整个工作区（不会带上被忽略的 bin/ 等目录）。
# --time-sync check|prepare|apply|rollback --time-server <地址>（rollback 可省略）：不动 Agent 二进制，只上传两个节点脚本并执行
#   install_agent_local.sh TIME_SYNC_ONLY=1（configure_time_sync_local.sh，按节点已有守护进程平滑校正，不跳变）。
# ALWAYS_EXCLUDE 中的节点（例如 HA 备机等不属于计算节点发布范围的机器）任何模式下都跳过。
# 结果写入 --report-dir（默认 ~/gpuops-agent-deploy-reports/<时间戳>/），每个节点一个文件，最后打印汇总。
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MAP_FILE="${MAP_FILE:-${ROOT_DIR}/my_ssh_keys/server_ssh_map.csv}"
KEY_DIR="${KEY_DIR:-${ROOT_DIR}/my_ssh_keys}"
TARGET_BASE="${TARGET_BASE:-/home}"
PROJECT_DIR_NAME="${PROJECT_DIR_NAME:-$(basename "${ROOT_DIR}")}"
SSH_TIMEOUT="${SSH_TIMEOUT:-10}"
ALWAYS_EXCLUDE="${ALWAYS_EXCLUDE:-}"

ARTIFACT_DIR=""
ROLLBACK=""
NODES_RAW=""
EXCLUDE_RAW=""
ALL=0
PARALLEL=1
DRY_RUN=0
REPORT_DIR=""
TIME_SYNC_ACTION=""
TIME_SYNC_SERVER="${TIME_SYNC_SERVER:-}"
TIME_SYNC_WAIT_SECONDS="180"

usage() {
  sed -n '2,21p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

while (($# > 0)); do
  case "$1" in
    --artifact) ARTIFACT_DIR="${2:?}"; shift 2 ;;
    --rollback) ROLLBACK="${2:?}"; shift 2 ;;
    --nodes) NODES_RAW="${NODES_RAW} ${2:?}"; shift 2 ;;
    --exclude) EXCLUDE_RAW="${EXCLUDE_RAW} ${2:?}"; shift 2 ;;
    --all) ALL=1; shift ;;
    --parallel) PARALLEL="${2:?}"; shift 2 ;;
    --dry-run) DRY_RUN=1; shift ;;
    --report-dir) REPORT_DIR="${2:?}"; shift 2 ;;
    --time-sync) TIME_SYNC_ACTION="${2:?}"; shift 2 ;;
    --time-server) TIME_SYNC_SERVER="${2:?}"; shift 2 ;;
    --time-wait) TIME_SYNC_WAIT_SECONDS="${2:?}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数：$1" >&2; usage >&2; exit 2 ;;
  esac
done

if [[ -n "${ROLLBACK}" && -n "${ARTIFACT_DIR}" ]]; then
  echo "--artifact 与 --rollback 只能选一个" >&2
  exit 2
fi
if [[ -z "${ROLLBACK}" && -z "${ARTIFACT_DIR}" ]]; then
  echo "需要 --artifact <发布目录> 或 --rollback latest|<备份文件名>" >&2
  exit 2
fi
if [[ "${ALL}" != "1" && -z "${NODES_RAW// /}" ]]; then
  echo "需要 --nodes <节点列表> 或 --all（先用 --nodes <一个节点> 做金丝雀）" >&2
  exit 2
fi
if [[ ! "${PARALLEL}" =~ ^[1-9][0-9]*$ ]]; then
  echo "--parallel 必须是正整数" >&2
  exit 2
fi
if [[ -n "${ROLLBACK}" && "${ROLLBACK}" != "latest" && ! "${ROLLBACK}" =~ ^node-agent\.[0-9A-Za-z.]+$ ]]; then
  echo "--rollback 只接受 latest 或 /var/backups/gpu-node-agent 下的文件名（node-agent.<时间戳>.<sha12>）" >&2
  exit 2
fi
if [[ -n "${TIME_SYNC_ACTION}" ]]; then
  [[ "${TIME_SYNC_ACTION}" =~ ^(check|prepare|apply|rollback)$ ]] \
    || { echo "--time-sync 只接受 check|prepare|apply|rollback" >&2; exit 2; }
  [[ -n "${ARTIFACT_DIR}" ]] || { echo "--time-sync 需要 --artifact（节点脚本取自发布目录）" >&2; exit 2; }
  [[ -n "${TIME_SYNC_SERVER}" || "${TIME_SYNC_ACTION}" == "rollback" ]] \
    || { echo "--time-sync ${TIME_SYNC_ACTION} 需要 --time-server <时间源地址>（或环境变量 TIME_SYNC_SERVER）" >&2; exit 2; }
  [[ -z "${TIME_SYNC_SERVER}" || "${TIME_SYNC_SERVER}" =~ ^[0-9A-Za-z.:-]+$ ]] || { echo "--time-server 不合法" >&2; exit 2; }
  [[ "${TIME_SYNC_WAIT_SECONDS}" =~ ^[0-9]+$ ]] || { echo "--time-wait 必须是秒数" >&2; exit 2; }
fi
[[ -f "${MAP_FILE}" ]] || { echo "映射表不存在：${MAP_FILE}" >&2; exit 2; }

AGENT_SHA=""
AGENT_LABEL=""
if [[ -n "${ARTIFACT_DIR}" ]]; then
  ARTIFACT_DIR="$(cd "${ARTIFACT_DIR}" && pwd)"
  for f in node-agent install_agent_local.sh configure_time_sync_local.sh SHA256SUMS; do
    [[ -f "${ARTIFACT_DIR}/${f}" ]] || { echo "发布目录缺少 ${f}：${ARTIFACT_DIR}" >&2; exit 2; }
  done
  (cd "${ARTIFACT_DIR}" && grep -E ' (node-agent|install_agent_local\.sh|configure_time_sync_local\.sh)$' SHA256SUMS | sha256sum -c --quiet -) \
    || { echo "发布目录校验失败（SHA256SUMS）" >&2; exit 2; }
  AGENT_SHA="$(sha256sum "${ARTIFACT_DIR}/node-agent" | awk '{print $1}')"
  AGENT_LABEL="$(env -i "${ARTIFACT_DIR}/node-agent" -version)"
  [[ "${AGENT_LABEL}" =~ ^v[0-9]+\.[0-9]+\+[0-9a-f]{12}\. ]] || { echo "node-agent 版本标签不含提交号：${AGENT_LABEL}" >&2; exit 2; }
fi

STAMP="$(date -u '+%Y%m%dT%H%M%SZ')"
REPORT_DIR="${REPORT_DIR:-${HOME}/gpuops-agent-deploy-reports/${STAMP}}"
mkdir -p "${REPORT_DIR}"
# 私钥只放在本进程的临时目录里，退出或中断时删除。
KEY_TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/agent-artifact-keys.XXXXXX")"
chmod 700 "${KEY_TMP_DIR}"
cleanup() { rm -rf -- "${KEY_TMP_DIR}"; }
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM
trap 'cleanup; exit 129' HUP

in_list() {
  local needle="$1" list=" ${2//,/ } "
  [[ "${list}" == *" ${needle} "* ]]
}

ssh_opts() {
  printf '%s\n' -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o UpdateHostKeys=no -o LogLevel=ERROR -o ConnectTimeout="${SSH_TIMEOUT}"
}

deploy_one() {
  local txt_file="$1" port="$2" ip="$3" node_id="$4" user="$5"
  local out="${REPORT_DIR}/${node_id}.txt"
  local key="${KEY_TMP_DIR}/${node_id}.key"
  local target="${TARGET_BASE}/${user}/${PROJECT_DIR_NAME}"
  local -a opts
  mapfile -t opts < <(ssh_opts)
  {
    echo "node=${node_id} ip=${ip} port=${port} user=${user} start=$(date '+%F %T')"
    if [[ ! -f "${KEY_DIR}/${txt_file}" ]]; then
      echo "RESULT node=${node_id} status=SKIPPED reason=key_missing"
      return 0
    fi
    (umask 077 && awk '/-----BEGIN OPENSSH PRIVATE KEY-----/{k=1} k{print} /-----END OPENSSH PRIVATE KEY-----/{if(k)exit}' \
      "${KEY_DIR}/${txt_file}" > "${key}")
    if ! grep -q "END OPENSSH PRIVATE KEY" "${key}"; then
      echo "RESULT node=${node_id} status=SKIPPED reason=no_private_key_block"
      return 0
    fi
    local -a ssh_cmd=(ssh -i "${key}" -p "${port}" "${opts[@]}" "${user}@${ip}")

    # 1. 预检
    local pre
    if ! pre="$("${ssh_cmd[@]}" "bash -s" <<EOF_PRE
set -u
echo "sudo_ok=\$(sudo -n -l /bin/bash '${target}/scripts/install_agent_local.sh' >/dev/null 2>&1 && echo yes || echo no)"
echo "service=\$(systemctl is-active gpu-node-agent 2>/dev/null || true)"
echo "nrestarts=\$(systemctl show -p NRestarts --value gpu-node-agent 2>/dev/null || true)"
echo "bin_sha256=\$(sha256sum /usr/local/bin/node-agent 2>/dev/null | awk '{print \$1}')"
echo "gpu_pids=\$(nvidia-smi --query-compute-apps=pid --format=csv,noheader 2>/dev/null | tr -d ' ' | sort -n | tr '\n' ' ')"
EOF_PRE
)"; then
      echo "RESULT node=${node_id} status=FAILED reason=ssh_preflight"
      return 0
    fi
    echo "${pre}" | sed 's/^/pre: /'
    local sudo_ok service gpu_before
    sudo_ok="$(sed -n 's/^sudo_ok=//p' <<<"${pre}")"
    service="$(sed -n 's/^service=//p' <<<"${pre}")"
    gpu_before="$(sed -n 's/^gpu_pids=//p' <<<"${pre}")"
    if [[ "${sudo_ok}" != "yes" ]]; then
      echo "RESULT node=${node_id} status=SKIPPED reason=sudoers_not_allowing_install_script"
      return 0
    fi
    if [[ "${service}" != "active" ]]; then
      echo "RESULT node=${node_id} status=SKIPPED reason=service_not_active(${service})"
      return 0
    fi
    if [[ "${DRY_RUN}" == "1" ]]; then
      echo "RESULT node=${node_id} status=DRY_RUN_OK"
      return 0
    fi

    # 2. 上传（回滚只需要脚本，不上传二进制；时间同步只上传两个节点脚本）
    local -a args
    if [[ -n "${ARTIFACT_DIR}" ]]; then
      local remote_bin="${target}/.deploy/node-agent.${AGENT_SHA:0:12}"
      local f dest
      local -a upload=(install_agent_local.sh configure_time_sync_local.sh)
      [[ -z "${TIME_SYNC_ACTION}" ]] && upload+=(node-agent)
      for f in "${upload[@]}"; do
        case "${f}" in
          node-agent) dest="${remote_bin}" ;;
          *) dest="${target}/scripts/${f}" ;;
        esac
        if ! "${ssh_cmd[@]}" "umask 077 && mkdir -p '${target}/scripts' '${target}/.deploy' && cat > '${dest}.upload' && mv -f '${dest}.upload' '${dest}'" \
          < "${ARTIFACT_DIR}/${f}"; then
          echo "RESULT node=${node_id} status=FAILED reason=upload_${f}"
          return 0
        fi
      done
      if [[ -n "${TIME_SYNC_ACTION}" ]]; then
        args=(TIME_SYNC_ONLY=1 "TIME_SYNC_ACTION=${TIME_SYNC_ACTION}" "TIME_SYNC_SERVER=${TIME_SYNC_SERVER}"
          "TIME_SYNC_WAIT_SECONDS=${TIME_SYNC_WAIT_SECONDS}")
      else
        args=(AGENT_BINARY_ONLY=1 "PREBUILT_AGENT_BIN=${remote_bin}" "PREBUILT_AGENT_SHA256=${AGENT_SHA}")
      fi
    else
      if [[ "${ROLLBACK}" == "latest" ]]; then
        args=(ROLLBACK_AGENT_BACKUP=latest)
      else
        args=("ROLLBACK_AGENT_BACKUP=/var/backups/gpu-node-agent/${ROLLBACK}")
      fi
    fi

    # 3. 安装（sudoers 只放行这一个脚本路径）
    local install_out rc=0
    install_out="$("${ssh_cmd[@]}" -n "sudo -n /bin/bash '${target}/scripts/install_agent_local.sh' ${args[*]}" 2>&1)" || rc=$?
    echo "${install_out}" | sed 's/^/install: /'
    local result_line
    result_line="$(grep -o -E '(AGENT_DEPLOY_RESULT|TIME_SYNC_RESULT)=.*' <<<"${install_out}" | tail -n 1)"
    if [[ -n "${ARTIFACT_DIR}" && -z "${TIME_SYNC_ACTION}" && "${rc}" == "0" ]]; then
      "${ssh_cmd[@]}" -n "rm -f '${target}/.deploy/node-agent.${AGENT_SHA:0:12}'" || true
    fi

    # 4. 复核
    local post gpu_after gone="" pid
    post="$("${ssh_cmd[@]}" "bash -s" <<'EOF_POST'
pid="$(systemctl show -p MainPID --value gpu-node-agent 2>/dev/null)"
echo "service=$(systemctl is-active gpu-node-agent 2>/dev/null || true)"
echo "nrestarts=$(systemctl show -p NRestarts --value gpu-node-agent 2>/dev/null || true)"
echo "bin_sha256=$(sha256sum /usr/local/bin/node-agent 2>/dev/null | awk '{print $1}')"
echo "main_pid=${pid}"
echo "gpu_pids=$(nvidia-smi --query-compute-apps=pid --format=csv,noheader 2>/dev/null | tr -d ' ' | sort -n | tr '\n' ' ')"
EOF_POST
)" || true
    echo "${post}" | sed 's/^/post: /'
    gpu_after="$(sed -n 's/^gpu_pids=//p' <<<"${post}")"
    for pid in ${gpu_before}; do
      if ! in_list "${pid}" "${gpu_after}"; then
        # 进程可能自然结束；再确认一次是否还存在。
        if ! "${ssh_cmd[@]}" -n "ps -p ${pid} >/dev/null 2>&1"; then
          gone="${gone} ${pid}"
        fi
      fi
    done
    local status="DEPLOYED"
    [[ -n "${TIME_SYNC_ACTION}" ]] && status="TIME_SYNC_DONE"
    if [[ "${rc}" != "0" ]]; then
      status="FAILED"
    elif [[ -n "${TIME_SYNC_ACTION}" && "${result_line}" != TIME_SYNC_RESULT=* ]]; then
      status="FAILED"
    elif [[ -n "${ARTIFACT_DIR}" && -z "${TIME_SYNC_ACTION}" && "$(sed -n 's/^bin_sha256=//p' <<<"${post}")" != "${AGENT_SHA}" ]]; then
      status="FAILED"
    elif [[ "$(sed -n 's/^service=//p' <<<"${post}")" != "active" ]]; then
      status="FAILED"
    fi
    [[ -n "${ROLLBACK}" && "${status}" == "DEPLOYED" ]] && status="ROLLED_BACK"
    echo "RESULT node=${node_id} status=${status} rc=${rc} gpu_pids_before=$(wc -w <<<"${gpu_before}") gpu_pids_gone=${gone:-none} ${result_line}"
  } > "${out}" 2>&1
  rm -f -- "${key}"
}

echo "STAMP=${STAMP}"
echo "REPORT_DIR=${REPORT_DIR}"
if [[ -n "${TIME_SYNC_ACTION}" ]]; then
  echo "ARTIFACT=${ARTIFACT_DIR}"
  echo "TIME_SYNC_ACTION=${TIME_SYNC_ACTION} TIME_SYNC_SERVER=${TIME_SYNC_SERVER}"
elif [[ -n "${ARTIFACT_DIR}" ]]; then
  echo "ARTIFACT=${ARTIFACT_DIR}"
  echo "AGENT_LABEL=${AGENT_LABEL}"
  echo "AGENT_SHA256=${AGENT_SHA}"
else
  echo "ROLLBACK=${ROLLBACK}"
fi
[[ "${DRY_RUN}" == "1" ]] && echo "DRY_RUN=1（只预检，不改动节点）"

pids=()
while IFS=',' read -r txt_file port ip node_id user <&3; do
  [[ "${txt_file}" == "txt文件名" ]] && continue
  txt_file="$(xargs <<<"${txt_file}")"; port="$(xargs <<<"${port}")"; ip="$(xargs <<<"${ip}")"
  node_id="$(xargs <<<"${node_id}")"; user="$(xargs <<<"${user}")"
  [[ -z "${txt_file}" || -z "${port}" || -z "${ip}" || -z "${node_id}" || -z "${user}" || "${user}" == "TODO" ]] && continue
  if [[ "${ALL}" != "1" ]] && ! in_list "${node_id}" "${NODES_RAW}"; then
    continue
  fi
  if in_list "${node_id}" "${EXCLUDE_RAW}"; then
    continue
  fi
  if in_list "${node_id}" "${ALWAYS_EXCLUDE}"; then
    echo "跳过 ${node_id}：在 ALWAYS_EXCLUDE 中"
    continue
  fi
  while (( $(jobs -rp | wc -l) >= PARALLEL )); do
    sleep 0.2
  done
  deploy_one "${txt_file}" "${port}" "${ip}" "${node_id}" "${user}" &
  pids+=("$!")
done 3< "${MAP_FILE}"
for pid in "${pids[@]}"; do
  wait "${pid}" || true
done

echo
echo "== 汇总"
grep -h '^RESULT ' "${REPORT_DIR}"/*.txt 2>/dev/null | sort -t= -k2 || echo "（没有处理任何节点）"
total="$(grep -h '^RESULT ' "${REPORT_DIR}"/*.txt 2>/dev/null | wc -l)"
bad="$(grep -h '^RESULT ' "${REPORT_DIR}"/*.txt 2>/dev/null | grep -c -v -E 'status=(DEPLOYED|ROLLED_BACK|DRY_RUN_OK|TIME_SYNC_DONE)' || true)"
echo "节点 ${total} 台，非成功 ${bad} 台；明细：${REPORT_DIR}"
[[ "${bad}" == "0" ]]
