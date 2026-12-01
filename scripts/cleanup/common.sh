#!/usr/bin/env bash
# Shared by provider cleanup and the scheduled/manual workflow.
export CLEANUP_DRY_RUN="${CLEANUP_DRY_RUN:-false}"

cleanup_parse_args() {
  CLEANUP_ARGS=()
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --dry-run) CLEANUP_DRY_RUN=true ;;
      *) CLEANUP_ARGS+=("$1") ;;
    esac
    shift
  done
}

cleanup_header() {
  printf '\nCleanup scope: %s\n' "$1"
  if [[ "${CLEANUP_DRY_RUN}" == "true" ]]; then
    echo "Mode: dry run (resources will only be listed)"
  else
    echo "Mode: delete after listing selected resources"
  fi
  printf 'TYPE\tNAME\tLOCATION\tID\n'
}

cleanup_report() {
  local kind="$1" resources="$2"
  jq -r --arg kind "${kind}" '.[] | [(.type // $kind), (.name // .infraID),
    (.location // .region // .zone // "global" | split("/")[-1]), (.id // .infraID // "-")] | @tsv' <<< "${resources}"
}

cleanup_change() {
  local mode="RUN"
  [[ "${CLEANUP_DRY_RUN}" == "true" ]] && mode="DRY RUN"
  printf '%s' "${mode}"
  printf ' %q' "$@"
  printf '\n'
  if [[ "${CLEANUP_DRY_RUN}" != "true" ]]; then
    # CLEANUP_CHANGE_TIMEOUT bounds one long-running change without altering what is printed.
    if [[ -n "${CLEANUP_CHANGE_TIMEOUT:-}" ]]; then
      CLEANUP_JOB_TIMEOUT="${CLEANUP_CHANGE_TIMEOUT}" cleanup_timeout "$@"
    else
      "$@"
    fi
  fi
}

cleanup_missing() {
  [[ "$1" == *"matched no objects"* || "$1" == *"No URLs matched"* || "$1" == *"was not found"* || "$1" == *"NOT_FOUND"* ]]
}

# Independent cleanups run as a bounded job pool. Each job logs to its own file,
# printed when it finishes, so concurrent output stays readable and one failure
# never stops the others. Interrupted work is retried by the next sweep.
CLEANUP_PARALLELISM="${CLEANUP_PARALLELISM:-4}"
[[ "${CLEANUP_PARALLELISM}" =~ ^[1-9][0-9]*$ ]] || { echo "CLEANUP_PARALLELISM must be a positive integer" >&2; exit 2; }
CLEANUP_JOB_TIMEOUT="${CLEANUP_JOB_TIMEOUT:-}"
CLEANUP_HEARTBEAT_SECONDS="${CLEANUP_HEARTBEAT_SECONDS:-300}"

# cleanup_timeout bounds external commands when coreutils timeout is available, so a
# hung delete cannot consume the whole workflow. Children are signalled too.
cleanup_timeout() {
  if [[ -n "${CLEANUP_JOB_TIMEOUT}" ]] && command -v timeout >/dev/null 2>&1; then
    timeout --kill-after=2m "${CLEANUP_JOB_TIMEOUT}" "$@"
  else
    "$@"
  fi
}

cleanup_jobs_init() {
  CLEANUP_JOBS_DIR="$1"
  CLEANUP_JOB_PIDS=()
  CLEANUP_JOB_NAMES=()
  CLEANUP_JOB_DONE=()
  CLEANUP_JOBS_RUNNING=0
  CLEANUP_JOBS_FAILED=0
  mkdir -p "${CLEANUP_JOBS_DIR}"
}

# cleanup_job_start [--no-timeout] NAME COMMAND... starts COMMAND in the background
# and records its job index in CLEANUP_JOB_LAST. Shell functions need --no-timeout
# and must bound their own external commands.
cleanup_job_start() {
  local wrap=cleanup_timeout index
  if [[ "$1" == "--no-timeout" ]]; then
    wrap=""
    shift
  fi
  local name="$1"
  shift
  while (( CLEANUP_JOBS_RUNNING >= CLEANUP_PARALLELISM )); do cleanup_job_reap_one; done
  index="${#CLEANUP_JOB_PIDS[@]}"
  echo "START ${name}"
  (
    code=0
    ${wrap} "$@" > "${CLEANUP_JOBS_DIR}/${index}.log" 2>&1 || code=$?
    echo "${code}" > "${CLEANUP_JOBS_DIR}/${index}.exit"
  ) &
  CLEANUP_JOB_PIDS+=("$!")
  CLEANUP_JOB_NAMES+=("${name}")
  CLEANUP_JOB_DONE+=(0)
  CLEANUP_JOBS_RUNNING=$((CLEANUP_JOBS_RUNNING + 1))
  CLEANUP_JOB_LAST="${index}"
}

# cleanup_job_reap_one waits for whichever running job finishes first.
cleanup_job_reap_one() {
  local i code waited=0 running
  while true; do
    for ((i = 0; i < ${#CLEANUP_JOB_PIDS[@]}; i++)); do
      [[ "${CLEANUP_JOB_DONE[i]}" == 0 && -f "${CLEANUP_JOBS_DIR}/${i}.exit" ]] || continue
      wait "${CLEANUP_JOB_PIDS[i]}" 2>/dev/null || true
      code="$(cat "${CLEANUP_JOBS_DIR}/${i}.exit")"
      CLEANUP_JOB_DONE[i]=1
      CLEANUP_JOBS_RUNNING=$((CLEANUP_JOBS_RUNNING - 1))
      cat "${CLEANUP_JOBS_DIR}/${i}.log"
      if [[ "${code}" == 0 ]]; then
        echo "DONE ${CLEANUP_JOB_NAMES[i]}"
      else
        [[ "${code}" == 124 || "${code}" == 137 ]] && code="${code}, timed out"
        echo "FAILED ${CLEANUP_JOB_NAMES[i]} (exit ${code}); the next sweep retries it" >&2
        CLEANUP_JOBS_FAILED=1
      fi
      return 0
    done
    sleep 1
    waited=$((waited + 1))
    if (( waited % CLEANUP_HEARTBEAT_SECONDS == 0 )); then
      running=""
      for ((i = 0; i < ${#CLEANUP_JOB_PIDS[@]}; i++)); do
        [[ "${CLEANUP_JOB_DONE[i]}" == 1 ]] || running+=" ${CLEANUP_JOB_NAMES[i]};"
      done
      echo "WAITING for${running}"
    fi
  done
}

# cleanup_jobs_wait drains the pool and fails if any job failed.
cleanup_jobs_wait() {
  while (( CLEANUP_JOBS_RUNNING > 0 )); do cleanup_job_reap_one; done
  return "${CLEANUP_JOBS_FAILED}"
}

# cleanup_job_exit INDEX prints a finished job's exit code.
cleanup_job_exit() {
  cat "${CLEANUP_JOBS_DIR}/$1.exit"
}
