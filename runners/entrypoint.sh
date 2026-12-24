#!/usr/bin/env bash
set -euo pipefail
umask 077

# Leave the root of the cgroup tree: Docker cannot limit the resources of job
# containers while it holds a process.
mkdir -p /sys/fs/cgroup/init
echo $$ > /sys/fs/cgroup/init/cgroup.procs
sed 's/^/+/; s/ / +/g' /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control

docker_driver="${DOCKER_STORAGE_DRIVER:-overlay2}"
docker_pid=
start_docker() {
    local args=(--host=unix:///var/run/docker.sock --group=docker --storage-driver="$1")
    dockerd "${args[@]}" > /tmp/dockerd.log 2>&1 &
    docker_pid=$!
    local attempt
    for ((attempt=0; attempt<45; attempt++)); do
        if docker info >/dev/null 2>&1; then return 0; fi
        if ! kill -0 "$docker_pid" 2>/dev/null; then break; fi
        sleep 1
    done
    return 1
}
runner_pid=
idle_pid=
cleanup() {
    if [[ -n "$idle_pid" ]]; then kill "$idle_pid" 2>/dev/null || true; fi
    if [[ -n "$runner_pid" ]]; then
        kill -TERM "$runner_pid" 2>/dev/null || true
        wait "$runner_pid" 2>/dev/null || true
    fi
    if [[ -n "$docker_pid" ]]; then kill -TERM "$docker_pid" 2>/dev/null || true; fi
    if [[ -n "$docker_pid" ]]; then wait "$docker_pid" 2>/dev/null || true; fi
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

if ! start_docker "$docker_driver"; then
    cat /tmp/dockerd.log >&2
    kill -TERM "$docker_pid" 2>/dev/null || true
    wait "$docker_pid" 2>/dev/null || true
    if [[ "$docker_driver" == vfs ]]; then exit 1; fi
    echo "Docker storage driver $docker_driver failed, falling back to vfs" >&2
    rm -rf /var/lib/docker
    if ! start_docker vfs; then
        cat /tmp/dockerd.log >&2
        exit 1
    fi
fi

config="$(cat)"
export HOME=/home/runner
# Jobs need root for apt-get and Docker. It is only root inside this container.
export RUNNER_ALLOW_RUNASROOT=1
cd "$HOME"

# The secrets above are handled under umask 077, but jobs must create ordinary
# files: containers running as other users read the checkout through bind mounts.
umask 022

jit="$(jq -er '.jit_config' <<< "$config")"
unset config
export ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/bin/job-started.sh
./run.sh --jitconfig "$jit" &
runner_pid=$!
unset jit
(
    sleep "${RUNNER_IDLE_SECONDS:?}" &
    sleep_pid=$!
    trap 'kill "$sleep_pid" 2>/dev/null || true; exit' TERM
    wait "$sleep_pid"
    if [[ -e /home/runner/.job-started ]]; then exit 0; fi
    echo "Runner did not receive a job within the idle timeout" >&2
    kill -TERM "$runner_pid" 2>/dev/null || true
) &
idle_pid=$!
wait "$runner_pid"
