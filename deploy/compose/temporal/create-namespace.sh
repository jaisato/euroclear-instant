#!/bin/sh
# Waits for the Temporal frontend and creates the application namespace once.
set -eu

ns="${APP_NAMESPACE:-payments}"

i=0
until temporal operator cluster health --command-timeout 5s >/dev/null 2>&1; do
  i=$((i + 1))
  if [ "$i" -gt 60 ]; then
    echo "temporal-namespace: frontend not healthy after 120s" >&2
    exit 1
  fi
  sleep 2
done

if temporal operator namespace describe --namespace "${ns}" --command-timeout 10s >/dev/null 2>&1; then
  echo "temporal-namespace: ${ns} already exists"
else
  temporal operator namespace create --namespace "${ns}" --retention 72h --command-timeout 10s
  echo "temporal-namespace: created ${ns}"
fi
