#!/usr/bin/env bash
# 从一个提交的干净源码构建一次发布产物（gpu-controller、node-agent、web/dist），供
# deploy_controller_artifact.sh / deploy_node_agent_artifact.sh 分发；节点上不再各自编译。
#
# 用法：
#   bash scripts/build_release_artifacts.sh [--ref <git-ref>] [--out-dir <目录>] [--skip-web]
#
# - 源码取自 `git archive <ref>`，工作区里未提交的改动、被忽略的 bin/、dist/、密钥等都不会进入产物；
# - 两个二进制都带 `<ref 的 12 位提交号>` 与构建时间（UTC）版本戳，node-agent 的标签形如 v3.1+<commit>.<build_at>；
# - Go 版本取 go.work 的 toolchain 行；可用 GOTOOLCHAIN 覆盖；
# - 输出目录（默认 release/<commit>-<build_at>/，已在 .gitignore 中）含：
#     gpu-controller  node-agent  web-dist.tar.gz  dist-manifest.sha256
#     install_agent_local.sh  configure_time_sync_local.sh（节点侧脚本，与二进制同一提交）
#     migrations.sha256（本提交的数据库迁移清单）  SHA256SUMS  MANIFEST
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REF="HEAD"
OUT_DIR=""
SKIP_WEB=0

usage() {
  sed -n '2,14p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

while (($# > 0)); do
  case "$1" in
    --ref) REF="${2:?--ref 需要参数}"; shift 2 ;;
    --out-dir) OUT_DIR="${2:?--out-dir 需要参数}"; shift 2 ;;
    --skip-web) SKIP_WEB=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数：$1" >&2; usage >&2; exit 2 ;;
  esac
done

commit_full="$(git -C "${ROOT_DIR}" rev-parse --verify "${REF}^{commit}")"
commit="${commit_full:0:12}"
build_at="$(date -u '+%Y%m%dT%H%M%SZ')"
if [[ -z "${OUT_DIR}" ]]; then
  OUT_DIR="${ROOT_DIR}/release/${commit}-${build_at}"
fi
if [[ -e "${OUT_DIR}" ]] && [[ -n "$(ls -A "${OUT_DIR}" 2>/dev/null)" ]]; then
  echo "输出目录已存在且非空：${OUT_DIR}" >&2
  exit 2
fi
mkdir -p "${OUT_DIR}"
OUT_DIR="$(cd "${OUT_DIR}" && pwd)"

if [[ -z "${GOTOOLCHAIN:-}" ]]; then
  GOTOOLCHAIN="$(git -C "${ROOT_DIR}" show "${commit_full}:go.work" 2>/dev/null | awk '$1=="toolchain"{print $2; exit}')"
  GOTOOLCHAIN="${GOTOOLCHAIN:-auto}"
fi
export GOTOOLCHAIN
# CGO 默认开启、动态链接 glibc：请在 glibc 版本不高于控制节点和计算节点的机器上构建。
export CGO_ENABLED="${CGO_ENABLED:-1}"

SRC="$(mktemp -d "${TMPDIR:-/tmp}/gpuops-release-src.XXXXXX")"
trap 'rm -rf "${SRC}"' EXIT
git -C "${ROOT_DIR}" archive --format=tar "${commit_full}" | tar -x -C "${SRC}"

echo "提交：${commit_full}"
echo "构建时间：${build_at}"
echo "Go：$(cd "${SRC}/controller" && go version)"
echo "输出：${OUT_DIR}"

echo "== gpu-controller"
(
  cd "${SRC}/controller"
  go build -trimpath -buildvcs=false \
    -ldflags "-X main.controllerCommit=${commit} -X main.controllerBuildAt=${build_at}" \
    -o "${OUT_DIR}/gpu-controller" .
)

echo "== node-agent"
(
  cd "${SRC}/node-agent"
  go build -trimpath -buildvcs=false \
    -ldflags "-X main.agentCommit=${commit} -X main.agentBuildAt=${build_at}" \
    -o "${OUT_DIR}/node-agent" .
)
agent_label="$(env -i "${OUT_DIR}/node-agent" -version)"
controller_version="$("${OUT_DIR}/gpu-controller" --version 2>/dev/null | head -n 1 || true)"
if [[ "${agent_label}" != *"+${commit}.${build_at}" ]]; then
  echo "node-agent 版本标签不含提交号与构建时间：${agent_label}" >&2
  exit 3
fi

if [[ "${SKIP_WEB}" != "1" ]]; then
  echo "== web/dist"
  (
    cd "${SRC}/web"
    pnpm install --frozen-lockfile
    pnpm run build
    node scripts/check-ui-translations.mjs
  )
  tar -C "${SRC}/web" -czf "${OUT_DIR}/web-dist.tar.gz" dist
  (cd "${SRC}/web/dist" && find . -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum) > "${OUT_DIR}/dist-manifest.sha256"
fi

# 节点侧脚本随产物一起分发，保证与二进制来自同一提交。
cp "${SRC}/scripts/install_agent_local.sh" "${SRC}/scripts/configure_time_sync_local.sh" "${OUT_DIR}/"

# 控制器启动时从检出目录的 database/migrations 读取迁移（不打进二进制）；记录本提交的迁移清单，
# deploy_controller_artifact.sh 据此确认控制节点检出与产物一致，并在重启后核对全部已应用。
(cd "${SRC}/database/migrations" && LC_ALL=C sha256sum -- *.sql) > "${OUT_DIR}/migrations.sha256"

(
  cd "${OUT_DIR}"
  files=(gpu-controller node-agent install_agent_local.sh configure_time_sync_local.sh migrations.sha256)
  [[ -f web-dist.tar.gz ]] && files+=(web-dist.tar.gz dist-manifest.sha256)
  sha256sum "${files[@]}" > SHA256SUMS
)

{
  echo "commit=${commit_full}"
  echo "commit_short=${commit}"
  echo "build_at=${build_at}"
  echo "go=$(cd "${SRC}/controller" && go version | awk '{print $3}')"
  echo "cgo_enabled=${CGO_ENABLED}"
  echo "node_agent_label=${agent_label}"
  echo "controller_version=${controller_version}"
  echo "migrations=$(wc -l < "${OUT_DIR}/migrations.sha256") latest=$(tail -n 1 "${OUT_DIR}/migrations.sha256" | awk '{print $2}')"
  if [[ "${SKIP_WEB}" != "1" ]]; then
    echo "web_dist_files=$(wc -l < "${OUT_DIR}/dist-manifest.sha256")"
    echo "node=$(node --version) pnpm=$(cd "${SRC}/web" && pnpm --version)"
  else
    echo "web_dist=skipped"
  fi
  echo "built_on=$(hostname)"
} > "${OUT_DIR}/MANIFEST"

echo
cat "${OUT_DIR}/MANIFEST"
echo
cat "${OUT_DIR}/SHA256SUMS"
echo
echo "完成：${OUT_DIR}"
