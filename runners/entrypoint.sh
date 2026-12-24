#!/usr/bin/env bash
set -euo pipefail
umask 077

# As the main process of a container (EC2), leave the root of the cgroup tree:
# Docker cannot limit the resources of job containers while it holds a process.
# In a MicroVM the supervisor is the main process and this is not needed.
if [[ $$ -eq 1 && -w /sys/fs/cgroup/cgroup.subtree_control ]]; then
    mkdir -p /sys/fs/cgroup/init
    echo $$ > /sys/fs/cgroup/init/cgroup.procs
    sed 's/^/+/; s/ / +/g' /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control
fi

docker_driver="${DOCKER_STORAGE_DRIVER:-vfs}"
docker_pid=
start_docker() {
    local args=(--host=unix:///var/run/docker.sock --group=docker --storage-driver="$1")
    if [[ -n "${DOCKER_DNS:-}" ]]; then
        args+=(--dns "$DOCKER_DNS")
    fi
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

# The MicroVM runtime exports Lambda variables such as AWS_REGION and the
# execution role credentials. Jobs must not inherit them: AWS_REGION would
# override a workflow's AWS_DEFAULT_REGION and the role is meant for logs only.
for name in $(compgen -e | grep -E '^(AWS_|_AWS_|LAMBDA_|_LAMBDA_|_HANDLER$|_X_AMZN)'); do
    unset "$name"
done

config="$(cat)"
export HOME=/home/runner
# The runtime forbids privilege escalation, so jobs that need root (apt-get,
# dpkg, sudo) can only work if the runner itself is root.
export RUNNER_ALLOW_RUNASROOT=1
cd "$HOME"

# The secrets above are handled under umask 077, but jobs must create ordinary
# files: containers running as other users read the checkout through bind mounts.
umask 022

case "${RUNNER_PROVIDER:?}" in
    github)
        jit="$(jq -er '.jit_config' <<< "$config")"
        unset config
        export ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/bin/job-started.sh
        ./run.sh --jitconfig "$jit" &
        runner_pid=$!
        unset jit
        ;;
    gitea)
        instance="$(jq -er '.instance_url' <<< "$config")"
        token="$(jq -er '.token' <<< "$config")"
        name="$(jq -er '.name' <<< "$config")"
        labels="$(jq -er '.labels | map(. + ":host") | join(",")' <<< "$config")"
        unset config
        gitea-runner register --no-interactive --ephemeral \
            --instance "$instance" --token-file /dev/stdin --name "$name" --labels "$labels" <<< "$token"
        unset token
        gitea-runner daemon &
        runner_pid=$!
        ;;
    *)
        echo "Unsupported runner provider" >&2
        exit 1
        ;;
esac
(
    sleep "${RUNNER_IDLE_SECONDS:?}" &
    sleep_pid=$!
    trap 'kill "$sleep_pid" 2>/dev/null || true; exit' TERM
    wait "$sleep_pid"
    if [[ "$RUNNER_PROVIDER" == github && -e /home/runner/.job-started ]]; then exit 0; fi
    # Gitea Runner removes its ephemeral registration as soon as it fetches a job.
    if [[ "$RUNNER_PROVIDER" == gitea && ! -e /home/runner/.runner ]]; then exit 0; fi
    echo "Runner did not receive a job within the idle timeout" >&2
    kill -TERM "$runner_pid" 2>/dev/null || true
) &
idle_pid=$!
wait "$runner_pid"
