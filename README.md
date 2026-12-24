# Runners GitHub Actions sur EC2 Spot

Une instance ARM64 démarre à la demande, exécute les jobs GitHub l’un après l’autre et s’éteint quand la file est vide. Le label `runs-on` choisit l’image du runner :

```yaml
runs-on: lcp-ubuntu-latest # registry.example.com/library/github-runner:ubuntu-latest
```

## Fonctionnement

```mermaid
flowchart LR
    EventBridge -->|chaque minute| Scaler["Lambda scaler"]
    Scaler -->|jobs en file ?| GitHub
    Scaler <--> DynamoDB["DynamoDB (file des jobs)"]
    Scaler -->|0 → 1| ASG["Auto Scaling group"]
    ASG --> EC2["Instance Spot"]
    EC2 -->|job suivant ?| Worker["Lambda worker"]
    Worker <--> DynamoDB
    EC2 -->|un conteneur par job| Image["Image du label"]
```

1. Chaque minute, EventBridge appelle la Lambda scaler. Elle lit les jobs en file sur GitHub, les enregistre dans DynamoDB et passe l’Auto Scaling group à 1.
2. L’instance demande un job à la Lambda worker, que seul son rôle IAM peut appeler. Elle reçoit l’image et une configuration JIT GitHub.
3. Elle lance un conteneur neuf, avec son propre daemon Docker. Conteneurs, réseaux et fichiers disparaissent avec le job.
4. Après `idle_seconds` sans job (10 minutes par défaut), elle est supprimée. Seuls restent alors les coûts des Lambdas, de DynamoDB et des secrets.

**Un seul job tourne à la fois.** Tous les labels partagent le même Auto Scaling group, limité à une instance : les autres jobs attendent leur tour. Les images sont en ARM64 sur EC2, un workflow qui dépend de binaires x64 doit être adapté.

Il n’y a ni webhook ni URL publique. Un job attend donc jusqu’à une minute avant d’être vu, y compris quand il dépend d’un job qui vient de finir. Une lecture ratée est rattrapée à la minute suivante.

Chaque lecture fait deux appels à GitHub par dépôt, plus un par run actif. Elle s’arrête à 40 dépôts et 60 runs actifs par route : les runs au-delà attendent que d’autres se terminent. La limite de GitHub est d’au moins 5 000 appels par heure et par installation.

### Spot

L’instance a 2 vCPU et 4 ou 8 Gio de mémoire selon le type obtenu parmi `instance_types`. AWS peut la reprendre avec deux minutes de préavis. Le contrôleur demande alors à GitHub de relancer le job, ce qui démarre une nouvelle instance :

- le job repart du début, dès que les autres jobs du même run sont terminés (GitHub refuse avant) ;
- il est relancé jusqu’à la troisième tentative, puis laissé en échec.

Un job qui déploie ou publie peut donc s’exécuter deux fois. Régler `spot = false` si ce n’est pas acceptable.

### Sécurité

Le daemon Docker de l’instance est rootless : un job est root dans son conteneur, mais pas sur l’instance, et n’atteint pas les identifiants AWS de celle-ci. L’instance sert toutefois plusieurs jobs à la suite. Ne pas y exécuter les workflows de forks inconnus.

## Images

[La CI](.github/workflows/publish-github-runner.yml) construit [`runners/Dockerfile`](runners/Dockerfile) pour amd64 et arm64 à chaque changement de `runners/` sur `main`, puis publie `ubuntu-24.04` et `ubuntu-latest`. L’instance vérifie le tag avant chaque job : une image publiée sert dès le job suivant.

Pour passer à Ubuntu 26.04, changer `UBUNTU_VERSION` dans le Dockerfile : le tag devient `ubuntu-26.04` et `ubuntu-latest` suit. L’ancien tag reste disponible mais n’est plus mis à jour.

Secrets requis : `DOCKER_REGISTRY_REGISTRY`, `DOCKER_REGISTRY_REPOSITORY`, `DOCKER_REGISTRY_USERNAME` et `DOCKER_REGISTRY_PASSWORD`. Le registre doit autoriser le `pull` anonyme.

## Configurer la GitHub App

- Permissions de dépôt : **Actions: Read and write** et **Administration: Read and write**.
- Webhook : inutile, décocher **Active**.

Le secret Secrets Manager contient, en JSON, `app_id` (numérique) et `private_key_pem`.

Déclarer une route par App dans `routes`, avec l’ID d’installation et `owners` (tous les dépôts d’un compte) ou `repositories` (nom en minuscules et ID). `default_label` sert aussi les jobs qui ne nomment aucun label de `runner_images`, comme un simple `runs-on: self-hosted`.

## Déployer

Prérequis : Go 1.26+, Terraform 1.6+, Docker avec Buildx, AWS CLI, un dépôt ECR et un secret par route, dans la même région.

```sh
export AWS_REGION=us-east-1
export ECR='<account-id>.dkr.ecr.us-east-1.amazonaws.com'
export IMAGE="$ECR/scalable-actions:v0.1.0"

aws ecr get-login-password | docker login --username AWS --password-stdin "$ECR"
docker buildx build --platform linux/arm64 --provenance=false --sbom=false --push -t "$IMAGE" .
aws ecr describe-images --repository-name scalable-actions \
  --image-ids "imageTag=${IMAGE##*:}" --query 'imageDetails[0].imageDigest' --output text

cp terraform/ec2/terraform.tfvars.example terraform/ec2/terraform.tfvars
# Renseigner l’URI ECR avec @sha256:…, le réseau, les images et les routes.
terraform -chdir=terraform/ec2 init
terraform -chdir=terraform/ec2 plan -out=scaler.tfplan
terraform -chdir=terraform/ec2 apply scaler.tfplan
```

Pour ajouter un label, ajouter une ligne à `runner_images` puis appliquer Terraform.

## Vérifier

```sh
go test ./...
terraform -chdir=terraform/ec2 init -backend=false
terraform -chdir=terraform/ec2 validate
```

Si un job reste en file, consulter les groupes CloudWatch `/aws/lambda/<name>-scaler` et `/aws/lambda/<name>-worker`, puis `journalctl -u gha-ec2-runner` sur l’instance.
