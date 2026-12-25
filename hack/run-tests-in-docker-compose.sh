#!/usr/bin/env bash

# Source: https://gist.github.com/joeycumines/e402f803c1bb6c4e1e36787ecc172fab

# Usage: hack/run-tests-in-docker-compose.sh DOCKER_COMPOSE_FILE_PATHS...
#
# Runs tests, or suites of tests, each modelled as a single docker compose
# (configuration) file. For simplicity, this implementation leverages the
# `--abort-on-container-exit` option of docker compose. This precludes support
# for container restart behavior.
#
# ALL tests will be run from the working directory of the caller, expected to
# be the root the project. This behavior is as deliberate measure to make it
# easier to include new dependencies, and share resources, e.g. images.
#
# WARNINGS:
# 1. This will nuke existing containers AND volumes (via compose file), before
#    running each test.
# 2. The TEST_COMPOSE_PROJECT_NAME environment variable scopes various
#    resources, meaning that, by default, at most one test can run at a time.
# 3. The TEST_COMPOSE_LOG_FILE environment variable can be set to specify a
#    file path where all container logs will be appended during/after runs.

# N.B. docker compose files
TEST_COMPOSE_FILES=("$@")

if [ "${#TEST_COMPOSE_FILES[@]}" -eq 0 ]; then
  echo "usage: hack/run-tests-in-docker-compose.sh DOCKER_COMPOSE_FILE_PATHS..." >&2
  exit 1
fi

# Test exit code is determined by the exit code of this service. Also used to
# filter the log output.
TEST_COMPOSE_SERVICE="${TEST_COMPOSE_SERVICE:-main}"

# defaults to the cwd
TEST_COMPOSE_PROJECT_DIRECTORY="${TEST_COMPOSE_PROJECT_DIRECTORY:-.}"

die() {
  echo FATAL "$@" >&2
  exit 1
}

# defaults to a compose-safe form of the basename of TEST_COMPOSE_PROJECT_DIRECTORY
if [ -z "$TEST_COMPOSE_PROJECT_NAME" ] &&
  ! TEST_COMPOSE_PROJECT_NAME="$( (cd "$TEST_COMPOSE_PROJECT_DIRECTORY" && v="$(pwd)" && slug="$(printf '%s' "$(basename "$v")" | tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9_-]+/-/g')" && printf 'integration-%s' "$slug"))"; then
  die "failed to set TEST_COMPOSE_PROJECT_NAME"
fi

# support certain docker settings passed in via environment variables
DOCKER_CMD="${DOCKER_CMD:-docker}"
DOCKER_FLAGS="${DOCKER_FLAGS:-}"

# ensure buildkit isn't disabled (required for secrets) and its format/output is plain
DOCKER_BUILDKIT=1
BUILDKIT_PROGRESS=plain
export DOCKER_BUILDKIT BUILDKIT_PROGRESS

# USAGE:
# linear_retry DELAY ATTEMPTS COMMAND ARGS...
linear_retry() {
  local delay attempts
  delay="$1"
  shift
  attempts="$1"
  shift
  for ((i = 0; i < attempts; i++)); do
    "$@" && return 0
    sleep "$delay"
  done
  return 1
}

# USAGE:
# locate_test DOCKER_COMPOSE_FILE_PATH
locate_test() { cat "$1" >/dev/null 2>&1; }

compose_command=()
active_test_file=""

# USAGE:
# capture_logs DOCKER_COMPOSE_FILE_PATH
capture_logs() {
  if [ -n "${TEST_COMPOSE_LOG_FILE:-}" ] && [ -n "${1:-}" ]; then
    build_compose_command "$1" logs --no-color --timestamps
    {
      printf '\n=== LOGS FOR TEST: %s ===\n' "$1"
      "${compose_command[@]}"
    } >>"$TEST_COMPOSE_LOG_FILE" 2>&1 || true
  fi
}

# USAGE:
# build_compose_command DOCKER_COMPOSE_FILE_PATH DOCKER_COMPOSE_SUBCOMMAND ARGS...
build_compose_command() {
  local f
  [ "$#" -ge 1 ] &&
    f="$1" &&
    shift &&
    compose_command=("$DOCKER_CMD" ${DOCKER_FLAGS} compose --file="$f" --project-directory="$TEST_COMPOSE_PROJECT_DIRECTORY" --project-name="$TEST_COMPOSE_PROJECT_NAME" "$@")
}

# USAGE:
# cleanup_test DOCKER_COMPOSE_FILE_PATH
cleanup_test() {
  local exit_code

  exit_code=0

  build_compose_command "$1" kill
  exec_test 0 1 "${compose_command[@]}" 2>/dev/null

  build_compose_command "$1" rm -f -s -v
  exec_test 1 3 "${compose_command[@]}" || exit_code=1

  build_compose_command "$1" down --rmi local --remove-orphans --volumes
  exec_test 1 3 "${compose_command[@]}" || exit_code=1

  return "$exit_code"
}

# USAGE:
# run_test DOCKER_COMPOSE_FILE_PATH
run_test() {
  local extra_up_args

  if ! [ "$#" -eq 1 ]; then
    echo "usage: run_test DOCKER_COMPOSE_FILE_PATH" >&2
    return 1
  fi

  if ! locate_test "$1"; then
    echo "failed to read file for test: $1" >&2
    return 1
  fi

  if ! extra_up_args="$(sed -n '/^#test:extra-up-args:[[:space:]]*/{
s/^#test:extra-up-args:[[:space:]]*\([^[:space:]].*\)[[:space:]]*$/\1/p
q
}' "$1")"; then
    echo "failed to read extra up args for test: $1" >&2
    return 1
  fi

  if ! {
    cleanup_test "$1" &&
      build_compose_command "$1" up \
        --menu=false \
        --build \
        --pull=missing \
        --quiet-pull \
        --force-recreate \
        --remove-orphans \
        --renew-anon-volumes \
        --attach="$TEST_COMPOSE_SERVICE" \
        --exit-code-from="$TEST_COMPOSE_SERVICE" \
        ${extra_up_args}
  }; then
    echo "failed to prepare for test: $1" >&2
    return 1
  fi

  printf 'START OF TEST: %s\n---\n' "$1"
  active_test_file="$1"
  "${compose_command[@]}" && exit_code=0 || exit_code="$?"
  active_test_file=""
  printf '\n\nexit code %s\n---\nEND OF TEST: %s\n' "$exit_code" "$1"

  capture_logs "$1"

  cleanup_test "$1" &&
    [ "${exit_code}" -eq 0 ] ||
    return 1
}

interrupted=0
cleanup() {
  exit_code="$?"

  # remove traps to avoid recursion on error and stop looping on interrupt
  trap - EXIT ERR INT TERM

  # Guarantee logs are dumped if the script is interrupted mid-test
  if [ -n "${active_test_file:-}" ]; then
    capture_logs "${active_test_file}"
    active_test_file=""
  fi

  for test_file in "${TEST_COMPOSE_FILES[@]}"; do
    locate_test "${test_file}" &&
      cleanup_test "${test_file}" ||
      true
  done
  # An interrupt must never be reported as a passing run, whatever the
  # interrupted compose process returned.
  if [ "$interrupted" -ne 0 ] && [ "$exit_code" -eq 0 ]; then
    exit_code=130
  fi
  exit "$exit_code"
}
trap cleanup EXIT ERR
trap 'interrupted=1; exit 130' INT TERM

start_time="$(date -u +%s)"
end_time=""
elapsed=""
number=0
count="$#"
name="$?"

# USAGE:
# echo_test MESSAGE...
echo_test() { echo "${number}/${count} [${name}]" "$@"; }

# exec_test COMMAND ARGS...
exec_test() {
  local delay attempts p
  delay="$1" &&
    shift &&
    attempts="$1" &&
    shift &&
    p="$(printf 'EXEC' && printf ' %q' "$@")" &&
    echo_test "$p" &&
    linear_retry "$delay" "$attempts" "$@"
}

finish_timing() { end_time="$(date -u +%s)" && elapsed="$(($end_time - $start_time))"; }

for test_file in "${TEST_COMPOSE_FILES[@]}"; do
  number="$((number + 1))" &&
    name="${test_file}" ||
    die "failed to increment test number"

  echo_test "START"

  if ! run_test "${name}"; then
    echo_test "FAILURE"
    finish_timing
    echo "FAILED test $number of $count in ${elapsed}s"
    exit 1
  fi

  echo_test "SUCCESS"
done

finish_timing
echo "PASSED $count tests in ${elapsed}s"
