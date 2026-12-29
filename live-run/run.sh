#!/usr/bin/env bash
# Starts the app built before and after the change against real MySQL and Postgres servers, calls it, and
# writes what it answered to the job summary. Exits with 1 if an answer is not the expected one.
set -euo pipefail

failed=0
checks=0

check() { # name got want
  checks=$((checks + 1))
  if [[ "$2" != "$3" ]]; then
    echo "UNEXPECTED $1: got [$2], want [$3]"
    failed=1
  fi
}

port=9000

run_app() { # build dialect hide
  local build=$1 dialect=$2 hide=$3 pid db_port user body status items message
  port=$((port + 1))

  if [[ $dialect == mysql ]]; then db_port=3306 user=root; else db_port=5432 user=postgres; fi

  DB_DIALECT=$dialect DB_HOST=127.0.0.1 DB_PORT=$db_port DB_USER=$user DB_PASSWORD=password DB_NAME=live \
    HTTP_PORT=$port METRICS_PORT=0 GOFR_TELEMETRY=false LOG_LEVEL=ERROR HIDE_INTERNAL_ERRORS=$hide \
    "./app-$build" > "app-$build-$dialect-$hide.log" 2>&1 &
  pid=$!

  for _ in $(seq 1 60); do
    [[ $(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/.well-known/alive") == 200 ]] && break
    sleep 0.5
  done

  for path in broken healthy empty; do
    body=$(mktemp)
    status=$(curl -s -o "$body" -w '%{http_code}' "http://127.0.0.1:$port/$path")
    items=$(jq '.data | length' "$body")
    message=$(jq -r '.error.message // "-"' "$body")

    echo "| $dialect | $build | $hide | /$path | $status | $items | $message |" | tee -a "$GITHUB_STEP_SUMMARY"

    local name="$dialect/$build/hide=$hide/$path"
    case "$path/$build" in
      broken/before)
        check "$name status" "$status" 200
        check "$name items" "$items" 1499
        ;;
      broken/after)
        check "$name status" "$status" 500
        check "$name items" "$items" 0
        if [[ $hide == true ]]; then
          check "$name message" "$message" "Internal Server Error"
        else
          check "$name message" "${message%%:*}" "failed to read rows of broken_orders"
        fi
        ;;
      healthy/*)
        check "$name status" "$status" 200
        check "$name items" "$items" 2000
        ;;
      empty/*)
        check "$name status" "$status" 200
        check "$name items" "$items" 0
        ;;
    esac
  done

  kill "$pid"
  wait "$pid" || true
}

{
  echo "### GetAll on $MYSQL_VERSION and $POSTGRES_VERSION"
  echo
  echo "- before: \`$BEFORE_SHA\` (\`development\` where the pull request branched off)"
  echo "- after: \`$AFTER_SHA\` (#4802)"
  echo "- \`/broken\` reads a view that fails at row 1500 of 2000"
  echo
  echo "| Database | Code | HIDE_INTERNAL_ERRORS | Request | Status | Items | Error message |"
  echo "|---|---|---|---|---|---|---|"
} | tee -a "$GITHUB_STEP_SUMMARY"

for dialect in mysql postgres; do
  for build in before after; do
    for hide in false true; do
      run_app "$build" "$dialect" "$hide"
    done
  done
done

echo "checked $checks answers" | tee -a "$GITHUB_STEP_SUMMARY"

# 8 app starts: 2 + 2 + 2 checks before the change, 3 + 2 + 2 after it.
check "number of checks" "$checks" 52

if [[ $failed != 0 ]]; then
  tail -n 20 app-*.log
fi

exit "$failed"
