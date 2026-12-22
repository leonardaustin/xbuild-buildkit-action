#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
if [[ -z ${IMAGE_TAG:-} || $IMAGE_TAG == -* ]]; then
  echo 'invalid tag: expected a non-empty image name not starting with -' >&2
  exit 1
fi
if [[ ${BUILD_PLATFORM:-} == -* ]]; then
  echo 'invalid platform: must not start with -' >&2
  exit 1
fi
docker_env=(PATH="$PATH" HOME="$HOME" DOCKER_CONFIG="${DOCKER_CONFIG:-$HOME/.docker}")
for key in DOCKER_HOST DOCKER_CONTEXT DOCKER_TLS_VERIFY DOCKER_CERT_PATH; do
  if [[ ${!key+x} ]]; then docker_env+=("$key=${!key}"); fi
done
configure_builder() {
  # The pinned importer stores all three AWS fields in cache-imports by default.
  printf '[history]\n  maxEntries = 0\n' > "$WORK/buildkitd.toml" || return 1
  docker buildx version | grep -qF 'v0.38.0 '
}
start_builder() {
  docker buildx create --name "$BUILDER" --driver docker-container --driver-opt "image=$KIT" \
    --driver-opt env.AWS_EC2_METADATA_DISABLED=true --buildkitd-config "$WORK/buildkitd.toml" >/dev/null || return 1
  trap 'docker buildx rm "$BUILDER" >/dev/null' EXIT
  docker buildx inspect "$BUILDER" --bootstrap | awk -v b="$BUILDER" \
    '/^Name:/ && !seen++ {n=($2==b)} /^Driver:/ {d=($2=="docker-container")} END {exit !(n && d)}'
}
check_history() {
  local history_refs
  history_refs=$(docker buildx history ls --builder "$BUILDER" --format '{{.Ref}}')
  [[ -z $history_refs ]] || { echo 's3cache: history' >&2; exit 1; }
}
prepare_helper() {
  local arch helper entry actual
  local sum=(sha256sum)
  if [[ $(uname -s) != Linux ]]; then
    echo 'unsupported runner OS (requires Linux)'
    return 1
  fi
  case $(uname -m) in
    x86_64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) echo 'unsupported runner architecture'; return 1 ;;
  esac
  helper=s3cache-linux-$arch
  if [[ ! -f bin/$helper ]] || ! cp "bin/$helper" "$WORK/s3cache" || [[ ! -x $WORK/s3cache ]]; then
    echo "missing or unavailable $helper"
    return 1
  fi
  if ! entry=$(awk -v name="$helper" '
    $2 == name || $2 == "*" name { print; count++ }
    END { exit (count != 1) }
  ' bin/SHA256SUMS); then
    echo "expected exactly one SHA256SUMS entry for $helper"
    return 1
  fi
  if ! command -v sha256sum >/dev/null; then sum=(shasum -a 256); fi
  if ! actual=$("${sum[@]}" < "$WORK/s3cache") ||
    [[ ! ${actual%% *} =~ ^[0-9a-f]{64}$ || $entry != "${actual%% *}  $helper" ]]; then
    echo "SHA-256 mismatch or check failed for $helper"
    return 1
  fi
}
if [[ $# == 0 ]]; then
  umask 077
  WORK=$(mktemp -d "$RUNNER_TEMP/xbuild.XXXXXXXX")
  trap 'rm -r "$WORK"' EXIT
  if [[ $CTX != /* ]]; then CTX=$GITHUB_WORKSPACE/$CTX; fi
  mode=image
  if ! reason=$(prepare_helper); then
    echo "::notice::XBuild cache skipped: $reason"
    mode=plain
  fi
  env -i "${docker_env[@]}" WORK="$WORK" KIT="$KIT" \
    GITHUB_WORKFLOW="${GITHUB_WORKFLOW:-}" GITHUB_JOB="${GITHUB_JOB:-}" \
    GITHUB_RUN_ID="$GITHUB_RUN_ID" GITHUB_RUN_ATTEMPT="$GITHUB_RUN_ATTEMPT" GITHUB_REPOSITORY_ID="$GITHUB_REPOSITORY_ID" \
    CTX="$CTX" IMAGE_TAG="$IMAGE_TAG" \
    BUILD_PLATFORM="${BUILD_PLATFORM:-}" BUILD_ARGS="${BUILD_ARGS:-}" \
    BUILD_LABELS="${BUILD_LABELS:-}" bash ./run.sh "$mode"
  exit
fi
plain_build() {
  local args=(-t "$IMAGE_TAG")
  local line line_number=0 LC_ALL=C
  if [[ -n ${BUILD_PLATFORM:-} ]]; then args+=(--platform "$BUILD_PLATFORM"); fi
  if [[ -n ${BUILD_ARGS:-} ]]; then
    while IFS= read -r line; do
      ((line_number+=1))
      line=${line%$'\r'}
      if [[ $line != *=* || ! ${line%%=*} =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]]; then
        printf 'build-args line %d must be KEY=VALUE with a valid environment variable name\n' "$line_number" >&2
        exit 1
      fi
      args+=(--build-arg "$line")
    done <<< "${BUILD_ARGS%$'\n'}"
  fi
  if [[ -n ${BUILD_LABELS:-} ]]; then
    line_number=0
    while IFS= read -r line; do
      ((line_number+=1))
      line=${line%$'\r'}
      if [[ $line != *=* || ! ${line%%=*} =~ ^[A-Za-z0-9][A-Za-z0-9._/-]*$ ]]; then
        printf 'labels line %d must be KEY=VALUE with a valid label key\n' "$line_number" >&2
        exit 1
      fi
      args+=(--label "$line")
    done <<< "${BUILD_LABELS%$'\n'}"
  fi
  # A failed bootstrap can also break the EXIT cleanup. Preserve Docker's status.
  set +e
  env -i "${docker_env[@]}" docker build "${args[@]}" -- "$CTX"
  exit "$?"
}
if [[ $1 == plain ]]; then plain_build; fi
export BUILDER="xb-${WORK##*/}"
if ! configure_builder; then
  echo '::notice::XBuild cache skipped: requires Docker Buildx v0.38.0 and a writable builder configuration'
  plain_build
fi
start_builder || plain_build
# Only the helper receives the runner's root-owned grant file.
{ sudo -n cat /run/xbuild-cache.env || echo 'Cache unavailable, building cold' >&2; } | "$WORK/s3cache" || {
  rc=$?
  check_history
  [[ $rc == 75 ]] || exit "$rc"
  docker buildx rm "$BUILDER" >/dev/null
  trap - EXIT
  BUILDER+=-cold
  start_builder || plain_build
  "$WORK/s3cache" </dev/null
}
check_history
