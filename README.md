# GitHub Actions runners on EC2 Spot

An ARM64 instance starts on demand, runs GitHub jobs one after another and shuts down when the queue is empty. The `runs-on` label selects the runner image:

```yaml
runs-on: lcp-ubuntu-latest # registry.example.com/library/github-runner:ubuntu-latest
```

## How it works

```mermaid
flowchart LR
    EventBridge -->|every minute| Scaler["Scaler Lambda"]
    Scaler -->|queued jobs?| GitHub
    Scaler <--> DynamoDB["DynamoDB (job queue)"]
    Scaler -->|0 → 1| ASG["Auto Scaling group"]
    ASG --> EC2["Spot instance"]
    EC2 -->|next job?| Worker["Worker Lambda"]
    Worker <--> DynamoDB
    EC2 -->|one container per job| Image["Label's image"]
```

1. Every minute, EventBridge invokes the scaler Lambda. It reads the queued jobs from GitHub, records them in DynamoDB and grows the Auto Scaling group: one instance per queued or running job, up to `max_instances`. The table only keeps waiting jobs: a request is deleted once its job has been picked up.
2. The instance asks the worker Lambda for a job; only the instance's IAM role can invoke it. It receives the image and a GitHub JIT configuration.
3. It starts a fresh container with its own Docker daemon. Containers, networks and files disappear with the job.
4. After two minutes without a job, an instance terminates itself if another one remains. The last one waits for `idle_seconds` (10 minutes by default). The group goes back to zero when no job is left. The only remaining costs are then the Lambdas, DynamoDB and the secrets.

**Each instance runs one job at a time.** All labels share the same Auto Scaling group, limited to `max_instances` (1 by default): other jobs wait their turn. The images are ARM64 on EC2, so a workflow that depends on x64 binaries must be adapted.

There is no webhook and no public URL. A job therefore waits up to one minute before it is seen, including when it depends on a job that has just finished. A failed read is made up for the next minute.

Each read makes two GitHub calls per repository, plus one per active run, and one more for each extra page of a long list. It covers at most 40 repositories and 60 active runs per route. Beyond that, successive reads take turns, so a job may wait a few more minutes before it is seen, and the group may grow more slowly because each read only counts the jobs it sees. A repository that returns an error does not stop the others, but a read ends early when GitHub's rate limit is reached. When GitHub is slow, a read serves the jobs it found in time, and the next one starts with another repository. The rate limit is at least 5,000 calls per hour per installation.

### Failures

- **An instance does not serve jobs**, for example because its setup failed. The scaler terminates it if it has not asked for a job 15 minutes after it was first seen, or if it was idle and has been silent for 10 minutes. If jobs wait, a new instance starts. An instance that was given a job is never terminated this way, because it makes no calls until the job ends.
- **The runner of a job cannot start**, for example because its image cannot be pulled or the GitHub App lost a permission. The job is tried again after 1, 2, 4 minutes and so on, up to one hour, until GitHub cancels it after a day. In the meantime, other jobs are served, and idle instances shut down if there are none.

### Spot

The instance has 2 vCPUs and 4 or 8 GiB of memory, depending on which of the `instance_types` is obtained. AWS can reclaim it with two minutes' notice. The controller then asks GitHub to rerun the job, which starts a new instance:

- the job starts over from the beginning, as soon as the other jobs in the same run have finished (GitHub refuses before that);
- it is rerun up to the third attempt, then left as failed.

A job that deploys or publishes can therefore run twice. Set `spot = false` if that is not acceptable.

### Security

The instance's Docker daemon is rootless: a job is root in its container, but not on the instance, and cannot reach the instance's AWS credentials. However, the instance serves several jobs in succession. Do not run workflows from unknown forks on it.

## Images

[CI](.github/workflows/publish-github-runner.yml) builds [`runners/Dockerfile`](runners/Dockerfile) for amd64 and arm64 on every change to `runners/` on `main`, then publishes:

- `ubuntu-24.04`;
- `ubuntu-26.04` and `ubuntu-latest`, which are the same image.

The instance checks the tag before each job: a published image is used from the next job onwards. The installed tools are the same, but the Ubuntu package versions differ.

Required secrets: `DOCKER_REGISTRY_REGISTRY`, `DOCKER_REGISTRY_REPOSITORY`, `DOCKER_REGISTRY_USERNAME` and `DOCKER_REGISTRY_PASSWORD`. The registry must allow anonymous `pull`.

## Configure the GitHub App

- Repository permissions: **Actions: Read and write** and **Administration: Read and write**.
- Webhook: not needed, uncheck **Active**.

The Secrets Manager secret contains, as JSON, `app_id` (numeric) and `private_key_pem`.

Declare one route per App in `routes`, with the installation ID and either `owners` (all of an account's repositories) or `repositories` (lowercase name and ID). `default_label` also serves jobs that do not name any label from `runner_images`, such as a plain `runs-on: self-hosted`.

## Deploy

Prerequisites: Go 1.26+, Terraform 1.6+, AWS credentials and one secret per route, in the same region.

```sh
export AWS_REGION=us-east-1

# The Lambda: Terraform uploads this binary in a zip.
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false \
  -tags lambda.norpc -ldflags="-s -w" -o build/bootstrap ./cmd/scaler

cp terraform/ec2/terraform.tfvars.example terraform/ec2/terraform.tfvars
# Fill in the network, images and routes.
terraform -chdir=terraform/ec2 init
terraform -chdir=terraform/ec2 plan -out=scaler.tfplan
terraform -chdir=terraform/ec2 apply scaler.tfplan
```

To update the Lambda, rerun `go build`, then apply Terraform. To add a label, add a line to `runner_images`, then apply Terraform.

## Verify

```sh
go test ./...
terraform -chdir=terraform/ec2 init -backend=false
terraform -chdir=terraform/ec2 validate
```

If a job stays queued, check the CloudWatch log groups `/aws/lambda/<name>-scaler` (`terminating`: a silent instance was replaced) and `/aws/lambda/<name>-worker` (`failed launch`: a runner could not start), then `journalctl -u gha-ec2-runner` on the instance.
