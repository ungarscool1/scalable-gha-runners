#!/bin/bash
# Runs GitHub jobs one after the other until the queue stays empty. Each job
# gets a new container of the image that its runs-on label selects.
set -euo pipefail
umask 077

: "${AWS_REGION:?}" "${WORKER_FUNCTION:?}" "${IDLE_SECONDS:?}"
export AWS_REGION AWS_PAGER=
response=/run/gha-ec2-runner/response.json

# The Docker daemon is rootless: a job is root in its container but an ordinary
# user on the instance, so it can neither alter the instance for the next job
# nor read the instance credentials from the metadata service.
uid=$(id -u gha-docker)
block_metadata=(OUTPUT -m owner --uid-owner "$uid" -d 169.254.169.254 -j REJECT)
iptables -C "${block_metadata[@]}" 2>/dev/null || iptables -I "${block_metadata[@]}"
export DOCKER_HOST="unix:///run/user/$uid/docker.sock"
timeout 60 bash -c 'until docker version >/dev/null 2>&1; do sleep 1; done'

metadata() {
    local url=http://169.254.169.254/latest token
    token=$(curl -fsS --max-time 5 -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' "$url/api/token") &&
        curl -fsS --max-time 5 -H "X-aws-ec2-metadata-token: $token" "$url/meta-data/$1"
}
instance_id=$(metadata instance-id)

# AWS reclaims a Spot instance two minutes after its notice. Give the job one
# more minute, then stop its runner so that GitHub ends the job at once instead
# of waiting for a lost runner. The controller then asks for a re-run.
(
    until metadata spot/instance-action >/dev/null 2>&1; do sleep 5; done
    echo "AWS reclaims this Spot instance" >&2
    sleep 60
    docker ps --quiet | xargs --no-run-if-empty docker stop --time 40
) &
watcher=$!
trap 'kill "$watcher" 2>/dev/null || true' EXIT
trap 'exit 143' TERM

# Asks the controller for a job. The answer has an image and a JIT
# configuration, or neither when no job is waiting.
request() {
    local status
    status=$(aws lambda invoke --function-name "$WORKER_FUNCTION" \
        --cli-binary-format raw-in-base64-out \
        --payload "{\"action\":\"$1\",\"instance_id\":\"$instance_id\"}" "$response") &&
        jq -e 'has("FunctionError") | not' <<< "$status" >/dev/null
}

run_job() {
    local image=$1
    # Tags move, so look for a new version each time. The local copy keeps the
    # runner working while the registry is down.
    docker pull --quiet "$image" || docker image inspect "$image" >/dev/null || return
    docker image prune --force >/dev/null
    # The image starts its own Docker daemon, hence --privileged and the volume.
    # Containers, networks and files of a job disappear with it.
    docker run --rm --interactive --privileged --volume /var/lib/docker \
        --env RUNNER_IDLE_SECONDS=120 --env RUNNER_MANUALLY_TRAP_SIG=1 \
        "$image" < "$response"
}

# One idle instance waits for IDLE_SECONDS, the others leave after two minutes.
# This leaves the controller time to see the jobs that follow a finished one.
last_job=$SECONDS
while true; do
    idle=$((SECONDS - last_job))
    action=next
    if ((idle >= 120)); then action=spare; fi
    if ((idle >= IDLE_SECONDS)); then action=drain; fi
    if ! request "$action"; then
        echo "The controller did not answer" >&2
        sleep 15
        continue
    fi
    if jq -e .draining "$response" >/dev/null; then exit 0; fi
    if image=$(jq -er .image "$response"); then
        run_job "$image" || echo "The runner of $image exited with an error" >&2
        last_job=$SECONDS
    fi
    rm -f "$response"
    sleep 10
done
