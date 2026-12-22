#!/usr/bin/env bash
set -euo pipefail
umask 077

docker_args=(--host=unix:///var/run/docker.sock --group=docker --storage-driver="${DOCKER_STORAGE_DRIVER:-vfs}")
if [[ -n "${DOCKER_DNS:-}" ]]; then
    docker_args+=(--dns "$DOCKER_DNS")
fi
dockerd "${docker_args[@]}" > /tmp/dockerd.log 2>&1 &
docker_pid=$!
runner_pid=
idle_pid=
cleanup() {
    if [[ -n "$idle_pid" ]]; then kill "$idle_pid" 2>/dev/null || true; fi
    if [[ -n "$runner_pid" ]]; then
        kill -TERM "$runner_pid" 2>/dev/null || true
        wait "$runner_pid" 2>/dev/null || true
    fi
    kill -TERM "$docker_pid" 2>/dev/null || true
    wait "$docker_pid" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

for ((attempt=0; attempt<45; attempt++)); do
    if docker info >/dev/null 2>&1; then break; fi
    if ! kill -0 "$docker_pid" 2>/dev/null; then break; fi
    sleep 1
done
if ! docker info >/dev/null 2>&1; then
    cat /tmp/dockerd.log >&2
    exit 1
fi

config="$(cat)"
export HOME=/home/runner
cd "$HOME"

case "${RUNNER_PROVIDER:?}" in
    github)
        jit="$(jq -er '.jit_config' <<< "$config")"
        unset config
        export ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/bin/job-started.sh
        gosu runner ./run.sh --jitconfig "$jit" &
        runner_pid=$!
        unset jit
        ;;
    gitea)
        instance="$(jq -er '.instance_url' <<< "$config")"
        token="$(jq -er '.token' <<< "$config")"
        name="$(jq -er '.name' <<< "$config")"
        labels="$(jq -er '.labels | map(. + ":host") | join(",")' <<< "$config")"
        unset config
        gosu runner gitea-runner register --no-interactive --ephemeral \
            --instance "$instance" --token-file /dev/stdin --name "$name" --labels "$labels" <<< "$token"
        unset token
        gosu runner gitea-runner daemon &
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
