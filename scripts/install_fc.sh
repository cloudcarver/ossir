#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST_DIR="${ROOT_DIR}/.dist/fc"
PKG_DIR="${DIST_DIR}/package"
ZIP_PATH="${DIST_DIR}/ossir-fc.zip"

FC_FUNCTION_NAME="${FC_FUNCTION_NAME:-ossir-pull}"
FC_TRIGGER_NAME="${FC_TRIGGER_NAME:-http}"
FC_CODE_BUCKET="${FC_CODE_BUCKET:-${OSSIR_OSS_META_BUCKET:-}}"
FC_CODE_OBJECT="${FC_CODE_OBJECT:-ossir/deploy/${FC_FUNCTION_NAME}.zip}"
FC_REGION="${FC_REGION:-${OSSIR_OSS_REGION:-}}"
FC_CODE_REGION="${FC_CODE_REGION:-${FC_REGION:-}}"
FC_ENDPOINT="${FC_ENDPOINT:-}"
FC_RUNTIME="${FC_RUNTIME:-custom.debian10}"
FC_HANDLER="${FC_HANDLER:-index.handler}"
FC_DESCRIPTION="${FC_DESCRIPTION:-ossir pull api backed by oss}"
FC_TIMEOUT="${FC_TIMEOUT:-60}"
FC_MEMORY_SIZE="${FC_MEMORY_SIZE:-512}"
FC_DISK_SIZE="${FC_DISK_SIZE:-512}"
FC_CPU="${FC_CPU:-0.35}"
FC_INSTANCE_CONCURRENCY="${FC_INSTANCE_CONCURRENCY:-16}"
FC_PORT="${FC_PORT:-8080}"
FC_TRIGGER_AUTH_TYPE="${FC_TRIGGER_AUTH_TYPE:-anonymous}"
FC_TRIGGER_METHODS="${FC_TRIGGER_METHODS:-GET,HEAD}"
FC_DISABLE_URL_INTERNET="${FC_DISABLE_URL_INTERNET:-false}"

require_env() {
  local name="$1"
  if [[ -z "${!name:-}" ]]; then
    echo "missing required environment variable: ${name}" >&2
    exit 1
  fi
}

require_command() {
  local name="$1"
  if ! command -v "$name" >/dev/null 2>&1; then
    echo "missing required command: ${name}" >&2
    exit 1
  fi
}

require_command go
require_command python3
require_command jq
require_command aliyun

require_env OSSIR_OSS_ENDPOINT
require_env OSSIR_OSS_ACCESS_KEY_ID
require_env OSSIR_OSS_ACCESS_KEY_SECRET
require_env OSSIR_OSS_BLOBS_BUCKET
require_env OSSIR_OSS_META_BUCKET

if [[ -z "${FC_CODE_BUCKET}" ]]; then
  echo "missing required environment variable: FC_CODE_BUCKET (or OSSIR_OSS_META_BUCKET)" >&2
  exit 1
fi
if [[ -z "${FC_REGION}" ]]; then
  echo "missing required environment variable: FC_REGION (or OSSIR_OSS_REGION)" >&2
  exit 1
fi
if [[ -z "${FC_CODE_REGION}" ]]; then
  echo "missing required environment variable: FC_CODE_REGION (or FC_REGION)" >&2
  exit 1
fi

if [[ -z "${FC_ENDPOINT}" ]]; then
  FC_ENDPOINT="fcv3.${FC_REGION}.aliyuncs.com"
fi

fc_cli() {
  aliyun fc --endpoint "${FC_ENDPOINT}" --read-timeout 120 --retry-count 3 "$@"
}

mkdir -p "${PKG_DIR}"
rm -f "${PKG_DIR}/ossir-fc" "${ZIP_PATH}"

(
  cd "${ROOT_DIR}"
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -o "${PKG_DIR}/ossir-fc" ./cmd/ossir-fc
)

python3 - "${PKG_DIR}" "${ZIP_PATH}" <<'PY'
import os
import sys
import zipfile

src_dir = sys.argv[1]
zip_path = sys.argv[2]

with zipfile.ZipFile(zip_path, "w", compression=zipfile.ZIP_DEFLATED) as zf:
    for name in sorted(os.listdir(src_dir)):
        path = os.path.join(src_dir, name)
        zf.write(path, arcname=name)
PY

aliyun oss cp "${ZIP_PATH}" "oss://${FC_CODE_BUCKET}/${FC_CODE_OBJECT}" --region "${FC_CODE_REGION}" --force >/dev/null

METHODS_JSON="$(
  jq -cn --arg methods "${FC_TRIGGER_METHODS}" '
    $methods
    | split(",")
    | map(gsub("^[[:space:]]+|[[:space:]]+$"; ""))
    | map(select(length > 0))
  '
)"

TRIGGER_CONFIG_JSON="$(
  jq -cn \
    --arg authType "${FC_TRIGGER_AUTH_TYPE}" \
    --argjson disableURLInternet "${FC_DISABLE_URL_INTERNET}" \
    --argjson methods "${METHODS_JSON}" \
    '{
      authType: $authType,
      disableURLInternet: $disableURLInternet,
      methods: $methods
    }'
)"

ENV_JSON="$(
  jq -cn \
    --arg endpoint "${OSSIR_OSS_ENDPOINT:-}" \
    --arg internalEndpoint "${OSSIR_OSS_INTERNAL_ENDPOINT:-}" \
    --arg region "${OSSIR_OSS_REGION:-}" \
    --arg authVersion "${OSSIR_OSS_AUTH_VERSION:-}" \
    --arg accessKeyID "${OSSIR_OSS_ACCESS_KEY_ID:-}" \
    --arg accessKeySecret "${OSSIR_OSS_ACCESS_KEY_SECRET:-}" \
    --arg securityToken "${OSSIR_OSS_SECURITY_TOKEN:-}" \
    --arg blobsBucket "${OSSIR_OSS_BLOBS_BUCKET:-}" \
    --arg metaBucket "${OSSIR_OSS_META_BUCKET:-}" \
    --arg blobPrefix "${OSSIR_BLOB_PREFIX:-}" \
    --arg repoPrefix "${OSSIR_REPO_PREFIX:-}" \
    --arg blobURLTTL "${OSSIR_BLOB_URL_TTL:-}" \
    '{
      OSSIR_OSS_ENDPOINT: $endpoint,
      OSSIR_OSS_INTERNAL_ENDPOINT: $internalEndpoint,
      OSSIR_OSS_REGION: $region,
      OSSIR_OSS_AUTH_VERSION: $authVersion,
      OSSIR_OSS_ACCESS_KEY_ID: $accessKeyID,
      OSSIR_OSS_ACCESS_KEY_SECRET: $accessKeySecret,
      OSSIR_FC_MODE: "http-server",
      OSSIR_OSS_SECURITY_TOKEN: $securityToken,
      OSSIR_OSS_BLOBS_BUCKET: $blobsBucket,
      OSSIR_OSS_META_BUCKET: $metaBucket,
      OSSIR_BLOB_PREFIX: $blobPrefix,
      OSSIR_REPO_PREFIX: $repoPrefix,
      OSSIR_BLOB_URL_TTL: $blobURLTTL
    } | with_entries(select(.value != ""))'
)"

CREATE_FUNCTION_BODY="$(
  jq -cn \
    --arg functionName "${FC_FUNCTION_NAME}" \
    --arg description "${FC_DESCRIPTION}" \
    --arg runtime "${FC_RUNTIME}" \
    --arg handler "${FC_HANDLER}" \
    --arg codeBucket "${FC_CODE_BUCKET}" \
    --arg codeObject "${FC_CODE_OBJECT}" \
    --argjson timeout "${FC_TIMEOUT}" \
    --argjson memorySize "${FC_MEMORY_SIZE}" \
    --argjson diskSize "${FC_DISK_SIZE}" \
    --argjson cpu "${FC_CPU}" \
    --argjson instanceConcurrency "${FC_INSTANCE_CONCURRENCY}" \
    --argjson port "${FC_PORT}" \
    --argjson environmentVariables "${ENV_JSON}" \
    '{
      functionName: $functionName,
      description: $description,
      runtime: $runtime,
      handler: $handler,
      timeout: $timeout,
      memorySize: $memorySize,
      diskSize: $diskSize,
      cpu: $cpu,
      instanceConcurrency: $instanceConcurrency,
      internetAccess: true,
      code: {
        ossBucketName: $codeBucket,
        ossObjectName: $codeObject
      },
      customRuntimeConfig: {
        command: ["/code/ossir-fc"],
        port: $port
      },
      environmentVariables: $environmentVariables
    }'
)"

UPDATE_FUNCTION_BODY="$(
  jq -cn \
    --arg description "${FC_DESCRIPTION}" \
    --arg runtime "${FC_RUNTIME}" \
    --arg handler "${FC_HANDLER}" \
    --arg codeBucket "${FC_CODE_BUCKET}" \
    --arg codeObject "${FC_CODE_OBJECT}" \
    --argjson timeout "${FC_TIMEOUT}" \
    --argjson memorySize "${FC_MEMORY_SIZE}" \
    --argjson diskSize "${FC_DISK_SIZE}" \
    --argjson cpu "${FC_CPU}" \
    --argjson instanceConcurrency "${FC_INSTANCE_CONCURRENCY}" \
    --argjson port "${FC_PORT}" \
    --argjson environmentVariables "${ENV_JSON}" \
    '{
      description: $description,
      runtime: $runtime,
      handler: $handler,
      timeout: $timeout,
      memorySize: $memorySize,
      diskSize: $diskSize,
      cpu: $cpu,
      instanceConcurrency: $instanceConcurrency,
      internetAccess: true,
      code: {
        ossBucketName: $codeBucket,
        ossObjectName: $codeObject
      },
      customRuntimeConfig: {
        command: ["/code/ossir-fc"],
        port: $port
      },
      environmentVariables: $environmentVariables
    }'
)"

CREATE_TRIGGER_BODY="$(
  jq -cn \
    --arg triggerName "${FC_TRIGGER_NAME}" \
    --arg description "ossir pull api http trigger" \
    --arg triggerConfig "${TRIGGER_CONFIG_JSON}" \
    '{
      triggerName: $triggerName,
      triggerType: "http",
      description: $description,
      triggerConfig: $triggerConfig
    }'
)"

UPDATE_TRIGGER_BODY="$(
  jq -cn \
    --arg description "ossir pull api http trigger" \
    --arg triggerConfig "${TRIGGER_CONFIG_JSON}" \
    '{
      description: $description,
      triggerConfig: $triggerConfig
    }'
)"

if fc_cli GetFunction --functionName "${FC_FUNCTION_NAME}" >/dev/null 2>&1; then
  fc_cli UpdateFunction --functionName "${FC_FUNCTION_NAME}" --body "${UPDATE_FUNCTION_BODY}" >/dev/null
  FUNCTION_ACTION="updated"
else
  fc_cli CreateFunction --body "${CREATE_FUNCTION_BODY}" >/dev/null
  FUNCTION_ACTION="created"
fi

if fc_cli GetTrigger --functionName "${FC_FUNCTION_NAME}" --triggerName "${FC_TRIGGER_NAME}" >/dev/null 2>&1; then
  fc_cli UpdateTrigger \
    --functionName "${FC_FUNCTION_NAME}" \
    --triggerName "${FC_TRIGGER_NAME}" \
    --body "${UPDATE_TRIGGER_BODY}" >/dev/null
  TRIGGER_ACTION="updated"
else
  fc_cli CreateTrigger \
    --functionName "${FC_FUNCTION_NAME}" \
    --body "${CREATE_TRIGGER_BODY}" >/dev/null
  TRIGGER_ACTION="created"
fi

TRIGGER_JSON=""
for _ in 1 2 3 4 5; do
  if TRIGGER_JSON="$(fc_cli GetTrigger --functionName "${FC_FUNCTION_NAME}" --triggerName "${FC_TRIGGER_NAME}" 2>/dev/null)"; then
    break
  fi
  sleep 2
done
if [[ -z "${TRIGGER_JSON}" ]]; then
  echo "trigger was created/updated but could not be fetched immediately" >&2
  exit 1
fi
TRIGGER_URL="$(printf '%s' "${TRIGGER_JSON}" | jq -r '.httpTrigger.urlInternet // .urlInternet // .body.httpTrigger.urlInternet // .body.urlInternet // empty')"

echo "function ${FUNCTION_ACTION}: ${FC_FUNCTION_NAME}"
echo "trigger ${TRIGGER_ACTION}: ${FC_TRIGGER_NAME}"
echo "code package: oss://${FC_CODE_BUCKET}/${FC_CODE_OBJECT}"
echo "fc endpoint: ${FC_ENDPOINT}"
if [[ -n "${TRIGGER_URL}" ]]; then
  echo "http trigger url: ${TRIGGER_URL}"
  echo "registry endpoint: ${TRIGGER_URL}/v2/"
fi
