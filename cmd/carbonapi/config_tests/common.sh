#!/usr/bin/env bash

_RUNNING_OS=$(uname -s)

get_listeners() {
  local pid=$1
  case "${_RUNNING_OS}" in
    "Linux")
      ss -H -ltnp | awk -v pid="$pid" 'index($0, "pid=" pid ",") {print $4}' | sort -u
      ;;
    "Darwin")
      lsof -nP -a -p "$pid" -iTCP -sTCP:LISTEN | awk 'NR > 1 {print $9}' | sort -u
      ;;
    *)
      echo "OS ${_RUNNING_OS} currently not supported to run this test" >&2
      return 130
      ;;
  esac
}

wait_for_listeners() {
  local pid=$1
  shift
  local deadline=$((SECONDS + 5)) listeners expected found
  while kill -0 "$pid" 2>/dev/null; do
    listeners=$(get_listeners "$pid") || return "$?"
    found=0
    for expected in "$@"; do
      if grep -Fxq -- "$expected" <<< "$listeners"; then
        found=$((found + 1))
      fi
    done
    if [[ $found -eq $# ]]; then
      printf '%s\n' "$listeners"
      return 0
    fi
    if [[ $SECONDS -ge $deadline ]]; then
      printf 'CarbonAPI did not open the expected listeners (%s). Found: %s\n' "$*" "$listeners" >&2
      return 1
    fi
    sleep 0.02
  done
  echo "CarbonAPI exited before opening its listeners" >&2
  return 1
}

cleanup() {
  kill "$carbonapi_pid" 2>/dev/null || :
  wait "$carbonapi_pid" 2>/dev/null || :
}

start_carbonapi() {
  echo "carbonapi -config \"$1\" &"
  ./carbonapi -config "$1" &
  carbonapi_pid=$!
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 131' QUIT
  trap 'exit 143' TERM
}
