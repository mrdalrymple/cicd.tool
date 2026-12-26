#!/bin/sh
# Runs the Docker engine and the server side by side. If either one exits, the
# other is stopped and the container exits, so that the restart policy (or
# Kubernetes) starts both again rather than leaving half a server running.
set -u

log() { echo "[entrypoint] $*" >&2; }

# The base image's entrypoint prepares the engine to run inside a container.
dockerd-entrypoint.sh dockerd --host=unix:///var/run/docker.sock --log-level=warn &
dockerd_pid=$!

waited=0
until docker info >/dev/null 2>&1; do
  if ! kill -0 "$dockerd_pid" 2>/dev/null; then
    log "the Docker engine exited while starting; is the container privileged?"
    exit 1
  fi
  waited=$((waited + 1))
  if [ "$waited" -ge 60 ]; then
    log "the Docker engine did not answer within 60 seconds"
    kill -TERM "$dockerd_pid" 2>/dev/null
    exit 1
  fi
  sleep 1
done
log "Docker engine ready"

cicd "$@" &
cicd_pid=$!

stopping=0
stop() {
  stopping=1
  kill -TERM "$cicd_pid" 2>/dev/null
}
trap stop TERM INT

while [ "$stopping" -eq 0 ] && kill -0 "$cicd_pid" 2>/dev/null && kill -0 "$dockerd_pid" 2>/dev/null; do
  sleep 1
done

engine_died=0
if kill -0 "$cicd_pid" 2>/dev/null && [ "$stopping" -eq 0 ]; then
  log "the Docker engine exited; stopping the server"
  engine_died=1
  kill -TERM "$cicd_pid" 2>/dev/null
fi
wait "$cicd_pid"
status=$?
# A server stopped because the engine died has failed, whatever it returned.
if [ "$engine_died" -eq 1 ] && [ "$status" -eq 0 ]; then
  status=1
fi

kill -TERM "$dockerd_pid" 2>/dev/null
wait "$dockerd_pid" 2>/dev/null
exit "$status"
