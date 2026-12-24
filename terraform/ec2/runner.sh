#!/bin/bash
set +x
set -euo pipefail
umask 077

config=/etc/gha-ec2-runner.json
runtime=/run/gha-ec2-runner
region=$(jq -er .region "$config")
worker=$(jq -er .worker "$config")
image=$(jq -er .image "$config")
idle_seconds=$(jq -er .idle_seconds "$config")
registry_parameter=$(jq -r '.registry_parameter // empty' "$config")

account=gha-docker
id "$account" >/dev/null 2>&1 || useradd --create-home --shell /usr/sbin/nologin "$account"
uid=$(id -u "$account")
if ! iptables -C OUTPUT -m owner --uid-owner "$uid" -d 169.254.169.254 -j REJECT 2>/dev/null; then
    iptables -I OUTPUT -m owner --uid-owner "$uid" -d 169.254.169.254 -j REJECT
fi

docker_runtime=/run/gha-rootless-docker
install -d -m 0700 -o "$account" -g "$account" "$docker_runtime"
install -d -m 0755 /home/runner
install -d -m 0700 -o "$account" -g "$account" /home/runner/_work
socket=$docker_runtime/docker.sock
export DOCKER_HOST="unix://$socket"
export AWS_PAGER=
auth_dir=
daemon_pid=
cleanup() {
    if [[ -n "$auth_dir" ]]; then rm -rf -- "$auth_dir"; fi
    if [[ -n "$daemon_pid" ]]; then kill "$daemon_pid" 2>/dev/null || true; fi
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

runuser -u "$account" -- env XDG_RUNTIME_DIR="$docker_runtime" \
    DOCKERD_ROOTLESS_ROOTLESSKIT_NET=slirp4netns \
    /usr/share/docker.io/contrib/dockerd-rootless.sh --host "$DOCKER_HOST" &
daemon_pid=$!
for ((attempt=0; attempt<60; attempt++)); do
    if docker info >/dev/null 2>&1; then break; fi
    kill -0 "$daemon_pid"
    sleep 1
done
docker info >/dev/null

if ! docker image inspect "$image" >/dev/null 2>&1; then
    if [[ -n "$registry_parameter" ]]; then
        auth_dir=$(mktemp -d "$runtime/registry.XXXXXX")
        export DOCKER_CONFIG="$auth_dir"
        registry=${image%%/*}
        if ! aws --region "$region" ssm get-parameter --name "$registry_parameter" --with-decryption \
            --output json |
            jq -cer --arg registry "$registry" \
                '.Parameter
                 | select(.Type == "SecureString")
                 | (.Value | fromjson)
                 | select([.username, .password] | all(type == "string" and length > 0))
                 | {auths:{($registry):{auth:([.username,.password] | join(":") | @base64)}}}' > "$auth_dir/config.json" 2>/dev/null; then
            echo "Could not read valid registry credentials from SSM" >&2
            exit 1
        fi
    fi
    docker pull --quiet "$image"
    if [[ -n "$auth_dir" ]]; then
        rm -rf -- "$auth_dir"
        auth_dir=
        unset DOCKER_CONFIG
    fi
fi

metadata=http://169.254.169.254/latest
token=$(curl -fsS --noproxy '*' --max-time 5 -X PUT \
    -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' "$metadata/api/token")
instance_id=$(curl -fsS --noproxy '*' --max-time 5 \
    -H "X-aws-ec2-metadata-token: $token" "$metadata/meta-data/instance-id")
unset token
[[ "$instance_id" =~ ^i-[0-9a-f]{17}$ ]]

request() {
    local payload status
    payload=$(jq -cn --arg action "$1" --arg instance "$instance_id" \
        '{action:$action,instance_id:$instance}')
    status=$(aws --region "$region" lambda invoke --function-name "$worker" \
        --cli-binary-format raw-in-base64-out --payload "$payload" \
        "$runtime/response.json")
    jq -e '(.StatusCode == 200) and (has("FunctionError") | not)' <<< "$status" >/dev/null
}

last_activity=$SECONDS
while true; do
    action=next
    if (( SECONDS - last_activity >= idle_seconds )); then action=drain; fi
    if ! request "$action"; then
        echo "Runner controller request failed" >&2
        sleep 15
        continue
    fi
    response=$(cat "$runtime/response.json")
    rm -f "$runtime/response.json"
    if jq -e '.draining == true' <<< "$response" >/dev/null; then
        exit 0
    fi
    if jit=$(jq -er '.jit_config | strings | select(length > 0)' <<< "$response"); then
        unset response
        # The configured image has the GitHub runner under /home/runner.
        # Bypass its legacy PAT and Docker-in-Docker bootstrap.
        docker run --rm -i --pull=never --init --user 0:0 \
            --security-opt no-new-privileges \
            --workdir /home/runner \
            --env RUNNER_ALLOW_RUNASROOT=1 --env HOME=/home/runner \
            --mount "type=bind,src=$socket,dst=/var/run/docker.sock" \
            --mount type=bind,src=/home/runner/_work,dst=/home/runner/_work \
            --entrypoint /bin/bash "$image" \
            -c 'IFS= read -r jit; exec ./run.sh --jitconfig "$jit" </dev/null' <<< "$jit" ||
            echo "GitHub runner exited with an error" >&2
        unset jit
        last_activity=$SECONDS
    fi
    sleep 10
done
