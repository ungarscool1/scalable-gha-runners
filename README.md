# Runners GitHub Actions et Gitea sur EC2 ou Lambda MicroVMs

Deux backends partagent la même Lambda Go, qui reçoit les webhooks `workflow_job` :

- **EC2** ([`terraform/ec2`](terraform/ec2)), pour GitHub. Une instance ARM64 démarre à la demande, exécute les jobs l’un après l’autre et s’éteint quand la file est vide.
- **Lambda MicroVMs** ([`terraform`](terraform)), pour GitHub et Gitea. Chaque job a sa propre VM.

## Backend EC2

Le label `runs-on` choisit l’image du runner :

```yaml
runs-on: lcp-ubuntu-latest # registry.example.com/library/github-runner:ubuntu-latest
```

La correspondance est la variable `runner_images`. Ajouter une ligne puis appliquer Terraform suffit pour un nouveau label. L’instance vérifie le tag dans le registre avant chaque job : une image publiée sert dès le job suivant.

1. Le webhook enregistre le job dans DynamoDB et passe l’Auto Scaling group à 1. Le rappel de chaque minute réveille aussi l’instance si un job attend encore, et retrouve les webhooks perdus.
2. L’instance demande un job à une seconde Lambda, que seul son rôle IAM peut appeler. Elle reçoit l’image et une configuration JIT GitHub.
3. Elle lance un conteneur neuf, avec son propre daemon Docker. Conteneurs, réseaux et fichiers disparaissent avec le job.
4. Après `idle_seconds` sans job (10 minutes par défaut), elle est supprimée. Seuls restent alors les coûts des Lambdas, de DynamoDB et des secrets.

Le daemon Docker de l’instance est rootless : un job est root dans son conteneur, mais pas sur l’instance, et n’atteint pas les identifiants AWS de celle-ci. L’instance sert toutefois plusieurs jobs à la suite, l’isolation est donc plus faible qu’avec une MicroVM par job. Ne pas y exécuter les workflows de forks inconnus.

**Un seul job tourne à la fois.** Tous les labels partagent le même Auto Scaling group, limité à une instance : les autres jobs attendent leur tour.

L’instance est en Spot par défaut, avec 2 vCPU et 4 ou 8 Gio de mémoire selon le type obtenu parmi `instance_types`. AWS peut la reprendre avec deux minutes de préavis. Le contrôleur demande alors à GitHub de relancer le job, ce qui démarre une nouvelle instance :

- le job repart du début, dès que les autres jobs du même run sont terminés (GitHub refuse avant) ;
- il est relancé jusqu’à la troisième tentative, puis laissé en échec ;
- la GitHub App doit avoir la permission **Actions: Read and write**, acceptée sur chaque installation.

Un job qui déploie ou publie peut donc s’exécuter deux fois. Régler `spot = false` si ce n’est pas acceptable. Les images étant en ARM64 sur EC2, un workflow qui dépend de binaires x64 doit être adapté.

### Images publiées

[La CI](.github/workflows/publish-github-runner.yml) construit la cible `github` pour amd64 et arm64 à chaque changement de `runners/` sur `main`, puis publie `ubuntu-24.04` et `ubuntu-latest`. Pour passer à Ubuntu 26.04, changer `UBUNTU_VERSION` dans [`runners/Dockerfile`](runners/Dockerfile) : le tag devient `ubuntu-26.04` et `ubuntu-latest` suit. L’ancien tag reste disponible mais n’est plus mis à jour. Secrets requis : `DOCKER_REGISTRY_REGISTRY`, `DOCKER_REGISTRY_REPOSITORY`, `DOCKER_REGISTRY_USERNAME` et `DOCKER_REGISTRY_PASSWORD`. Le registre doit autoriser le `pull` anonyme.

### Passer des MicroVMs à EC2

1. Fusionner sur `main` et attendre la publication de l’image par la CI. Les images antérieures n’ont pas le bon point d’entrée.
2. Publier l’image de la Lambda sur ECR ([Déployer](#déployer)) et reporter son digest dans `terraform/ec2/terraform.tfvars`, à partir de [l’exemple](terraform/ec2/terraform.tfvars.example). Reprendre les routes de la stack MicroVM. Pour que les workflows existants continuent de fonctionner, ajouter leur ancien label à `runner_images`, par exemple `"microvm-docker-github"`.
3. Appliquer `terraform/ec2`. Les deux stacks cohabitent, sous des noms différents.
4. Dans chaque GitHub App, passer la permission **Actions** à **Read and write**, puis remplacer l’URL du webhook par celle de `terraform -chdir=terraform/ec2 output webhook_urls`. Remettre l’ancienne URL suffit pour revenir en arrière.
5. Une fois les jobs vérifiés, supprimer la stack MicroVM avec `terraform -chdir=terraform destroy`.

## Backend MicroVM

Un webhook signé `workflow_job` de GitHub ou Gitea déclenche une Lambda Go. La Lambda enregistre la demande dans DynamoDB, puis lance une MicroVM éphémère avec son propre daemon Docker. Le runner quitte après un job et la Lambda demande la suppression de la VM.

### Architecture

```mermaid
flowchart LR
    Forge["GitHub / Gitea"] -->|webhook| Lambda["Lambda Go"]
    Lambda <-->|verrou et état du job| DynamoDB
    Lambda -->|RunMicrovm| VM["MicroVM éphémère"]
    VM -->|inscription et fin du runner| Lambda
    Terraform --> CloudFormation
    CloudFormation --> Image["Image MicroVM"]
    Image -.->|snapshot de départ| VM
```

Terraform déploie l’infrastructure et confie la construction des images MicroVM à CloudFormation. **La Lambda Go lance chaque VM** avec `RunMicrovm`, en passant l’ARN et la version de son image. [Configuration Terraform](terraform/microvms.tf) · [Code du lancement](cmd/scaler/launch.go)

DynamoDB déduplique les livraisons par route, dépôt, job et tentative. La Lambda conserve l’identifiant de la VM et réutilise le même jeton d’idempotence lors d’un nouvel appel AWS. Au démarrage, la VM échange un ticket à usage unique contre les données d’inscription du runner. À sa sortie, elle appelle le contrôleur, qui déclenche `TerminateMicrovm`. EventBridge rappelle la même Lambda chaque minute pour reprendre les lancements et les arrêts en attente. La durée maximale AWS permet de récupérer une VM qui ne signale plus sa sortie. [Cycle de vie des MicroVMs](https://docs.aws.amazon.com/lambda/latest/dg/microvms-launching.html)

## Images et outils du runner

| Fichier | Rôle |
| --- | --- |
| [`Dockerfile`](Dockerfile) | Image OCI ARM64 de la Lambda qui reçoit les webhooks. Cette image est publiée sur ECR. |
| [`runners/Dockerfile`](runners/Dockerfile) | Base Ubuntu 24.04 commune avec Git, Node.js, Docker Engine, Compose et Buildx. Les cibles `github` et `gitea` ajoutent le binaire propre à chaque forge. |
| [`Makefile`](Makefile) | `make runner-bundles` produit deux ZIP ARM64. Chaque ZIP reprend le Dockerfile du runner, sélectionne la cible de la forge et définit le superviseur Go comme point d’entrée. |

Le Dockerfile de ce dépôt est une adaptation du runner Ubuntu d’origine. Il reprend Ubuntu 24.04, Node.js et un `dockerd` dédié par runner. La base fournit les outils communs. Les compilateurs, Go, AWS CLI, Helm, `kubectl` et les serveurs PostgreSQL ou MySQL de l’ancien runner sont à ajouter selon les workflows. Pour personnaliser l’image, ajouter les outils partagés à l’étape `base` ou modifier la cible de la forge concernée, puis régénérer les ZIP.

Terraform téléverse les ZIP sur S3 pour construire les snapshots. Le snapshot contient les outils et le superviseur. Le daemon Docker et l’inscription GitHub ou Gitea démarrent lors du hook `/run`, après la création de la VM. [Construction des images MicroVM](https://docs.aws.amazon.com/lambda/latest/dg/microvms-images.html)

## Prérequis

- Une région AWS qui propose Lambda MicroVMs, par exemple l’Irlande `eu-west-1` ou Francfort `eu-central-1`. Utiliser la même région pour la Lambda et son dépôt ECR.
- Go 1.26+, Terraform 1.6+, Docker avec Buildx, AWS CLI et un dépôt ECR existant pour l’image du contrôleur.
- Un secret Secrets Manager par route. Terraform reçoit l’ARN du secret. Avec une clé KMS client, ajouter `kms:Decrypt` pour le rôle de la Lambda sur cette clé.
- Pour une instance Gitea privée, un connecteur de sortie Lambda vers le VPC qui peut la joindre. Configurer son ARN dans le profil via `egress_connector`. La MicroVM doit aussi pouvoir joindre la Lambda de contrôle et ses registres. [Réseau des MicroVMs](https://docs.aws.amazon.com/lambda/latest/dg/microvms-networking.html)

## Déployer

```sh
export AWS_REGION=eu-west-1
export ECR_REGISTRY='<account-id>.dkr.ecr.eu-west-1.amazonaws.com'
export ECR_REPOSITORY=scalable-actions
export IMAGE_TAG=v0.1.0

aws ecr get-login-password --region "$AWS_REGION" |
  docker login --username AWS --password-stdin "$ECR_REGISTRY"

docker buildx build --platform linux/arm64 --provenance=false --sbom=false \
  --push -t "$ECR_REGISTRY/$ECR_REPOSITORY:$IMAGE_TAG" .

aws ecr describe-images --repository-name "$ECR_REPOSITORY" \
  --image-ids "imageTag=$IMAGE_TAG" --query 'imageDetails[0].imageDigest' --output text

make runner-bundles
cp terraform/terraform.tfvars.example terraform/terraform.tfvars
# Renseigner l’URI ECR avec @sha256:…, les routes, les profils et les ARN des secrets.
terraform -chdir=terraform init
terraform -chdir=terraform plan -out=scaler.tfplan
terraform -chdir=terraform apply scaler.tfplan
terraform -chdir=terraform output -json webhook_urls
```

Le profil choisit la taille de la MicroVM, le délai d’attente d’un job, la durée maximale et le stockage Docker. Par défaut, la taille est de 2 Gio. Le disque racine et la mémoire visible de la VM valent quatre fois la mémoire minimale du profil (mesuré avec `df` : 2 048 Mio donnent 8 Gio de disque, 4 096 Mio donnent 16 Gio, 8 192 Mio donnent 32 Gio). L’image du runner occupe environ 3 Gio du disque ; `docker build` et `docker pull` des workflows partagent le reste. Le quota de mémoire des MicroVMs compte la mémoire minimale : avec 8 Go de quota, 4 096 Mio autorisent 2 VMs simultanées, d’où `max_concurrent = 2` ; avec 2 048 Mio, 4 VMs. Le driver Docker est `overlay2`, avec repli automatique sur `vfs` si `dockerd` ne démarre pas. Le DNS Docker utilise `169.254.169.253` par défaut. Ajuster `docker_dns` pour un réseau qui utilise un autre résolveur. [Tailles des MicroVMs](https://docs.aws.amazon.com/lambda/latest/dg/microvms-images.html#microvms-sizing) · [Retour d’expérience Docker et DNS](https://awsteele.com/blog/2026/06/23/some-notes-on-lambda-microvms.html)

Chaque profil plafonne ses MicroVMs simultanées avec `max_concurrent` (10 par défaut, `0` pour désactiver). Au-delà, la demande reste en attente et le rappel de chaque minute la relance dès qu’un runner termine, tant que sa fenêtre de lancement de 6 heures n’est pas close. DynamoDB tient un compteur par profil, mis à jour avec le job dans une même transaction. Un balayage libère les emplacements dont la VM a dépassé sa durée maximale sans signaler sa sortie. Ce plafond ne remplace pas les quotas AWS du compte : le quota « Max allocated ARM_64 MicroVM memory » borne la mémoire totale des VMs (8 Go sur un compte neuf, soit 4 VMs de 2 Gio). Régler `max_concurrent` en conséquence et demander une hausse du quota pour davantage de parallélisme.

La Lambda réserve 20 exécutions concurrentes par défaut. Si le quota du compte ne le permet pas, régler `lambda_reserved_concurrency = -1` pour utiliser la capacité non réservée du compte.

Un webhook qui reçoit un 429 (limite de concurrence de la Lambda) ou un 5xx n’est pas rejoué par GitHub. Toutes les deux minutes, le contrôleur lit le journal des livraisons de chaque App GitHub, demande à GitHub de renvoyer les `workflow_job queued` en échec (au plus 10 par passage et 6 tentatives par livraison) et laisse la déduplication par job éviter les doublons. Toutes les trois minutes, un rattrapage compare les jobs que GitHub affiche encore en file (dépôts de la route, runs en file ou en cours) aux runners déjà en route, et lance les VMs manquantes : un job reste sinon en file si sa VM est partie avec un autre job ou si son lancement a été abandonné. Il utilise l’URL de rappel mémorisée par le dernier webhook reçu. Avant de lancer une VM, il vérifie aussi auprès de GitHub que le job n’a pas été annulé ou supprimé, pour ne pas démarrer de VM inutile. Un job déjà démarré ou terminé garde sa VM : un runner prend n’importe quel job en file du dépôt, pas forcément celui pour lequel il a été lancé, donc sauter ce lancement laisserait un autre job sans runner. Dans la VM, le runner répète l’appel `/bootstrap` pendant trois minutes tant qu’il reçoit un 429. Gitea ne propose pas ce rattrapage.

## Configurer les forges

- **GitHub.** Configurer une GitHub App avec les permissions de dépôt **Actions: Read** et **Administration: Read and write**. Activer l’événement **Workflow job** et installer l’App sur les dépôts voulus. Le secret JSON contient `webhook_secret`, `app_id` numérique et `private_key_pem`. Renseigner l’ID d’installation et les noms de dépôts en minuscules associés à leurs IDs dans la route. Utiliser l’URL Terraform comme URL du webhook de l’App. Une route couvre plusieurs dépôts d’une même installation. Pour autoriser tous les dépôts d’un compte, renseigner `owners = ["mon-compte"]` à la place de `repositories` (ou en plus). **Plusieurs Apps, une seule Lambda.** Déclarer une route par App, par exemple une pour le compte personnel et une pour l’organisation. Chaque route a son secret, son installation et son URL de webhook, à saisir dans l’App correspondante. Le workflow sélectionne son profil avec `runs-on: [self-hosted, microvm-docker-github]`. Pour servir aussi un simple `runs-on: self-hosted`, renseigner `default_profile` dans la route : un job sans nom de profil l’utilise si tous ses labels sont couverts par ce profil. [API GitHub JIT](https://docs.github.com/en/rest/actions/self-hosted-runners#create-configuration-for-a-just-in-time-runner-for-a-repository)
- **Gitea.** Utiliser une version avec le webhook `workflow_job` et les runners éphémères, par exemple Gitea 1.26. Créer un webhook de dépôt JSON pour **Workflow job**. Le secret JSON contient `webhook_secret` et le `registration_token` du dépôt. Le token réutilisable sert à l’enregistrement puis le daemon démarre en mode éphémère. Le workflow sélectionne son profil avec `runs-on: microvm-docker-gitea`. [Webhooks Gitea](https://docs.gitea.com/1.26/usage/repository/webhooks/) · [Enregistrement éphémère](https://docs.gitea.com/runner/registration/)

La MicroVM n’accepte aucun trafic entrant via son connecteur. Son rôle AWS peut uniquement émettre les logs du runner dans le groupe CloudWatch prévu. Les identifiants de déploiement d’un workflow peuvent être obtenus séparément, par exemple via OIDC.

## Vérifier

```sh
go test ./...
make runner-bundles
terraform -chdir=terraform init -backend=false
terraform -chdir=terraform validate
terraform -chdir=terraform/ec2 init -backend=false
terraform -chdir=terraform/ec2 validate
```

Après déploiement, exécuter un workflow par forge qui lance `docker run --rm hello-world`, résout un nom DNS depuis un conteneur et utilise Compose ou Buildx. Redélivrer son webhook et vérifier qu’AWS ne démarre qu’une seule VM pour cette tentative. Contrôler que la VM est terminée après la sortie du runner. En cas d’échec au démarrage, consulter les groupes CloudWatch `/aws/lambda/<name>` et `/aws/lambda/microvms/<name>/jobs`, puis relancer le job.
