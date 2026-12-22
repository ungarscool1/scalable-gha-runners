data "aws_region" "current" {}
data "aws_caller_identity" "current" {}

locals {
  lambda_arn_prefix = "arn:${data.aws_partition.current.partition}:lambda:${data.aws_region.current.region}"
  managed_connector = "${local.lambda_arn_prefix}:aws:network-connector:aws-network-connector"
  internet_egress   = "${local.managed_connector}:INTERNET_EGRESS"
  no_ingress        = "${local.managed_connector}:NO_INGRESS"
  runner_bundles = {
    for name in toset([for p in values(var.profiles) : p.provider]) :
    name => "${var.runner_bundle_directory}/${name}.zip"
  }
  lambda_trust_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow", Action = "sts:AssumeRole", Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

resource "aws_s3_bucket" "artifacts" {
  bucket = "${var.name}-${data.aws_caller_identity.current.account_id}-${data.aws_region.current.region}"
}

resource "aws_s3_bucket_public_access_block" "artifacts" {
  bucket                  = aws_s3_bucket.artifacts.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_object" "runner" {
  for_each    = local.runner_bundles
  bucket      = aws_s3_bucket.artifacts.id
  key         = "runners/${each.key}-${filesha256(each.value)}.zip"
  source      = each.value
  source_hash = filesha256(each.value)

  lifecycle {
    create_before_destroy = true
  }
  depends_on = [aws_s3_bucket_public_access_block.artifacts]
}

resource "aws_cloudwatch_log_group" "image_builds" {
  name              = "/aws/lambda/microvms/${var.name}/build"
  retention_in_days = 7
}

resource "aws_cloudwatch_log_group" "runners" {
  name              = "/aws/lambda/microvms/${var.name}/jobs"
  retention_in_days = 7
}

resource "aws_iam_role" "image_build" {
  name               = "${var.name}-image-build"
  assume_role_policy = local.lambda_trust_policy
}

resource "aws_iam_role_policy" "image_build" {
  role = aws_iam_role.image_build.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = "s3:GetObject"
        Resource = "${aws_s3_bucket.artifacts.arn}/runners/*"
      },
      {
        Effect   = "Allow"
        Action   = "logs:CreateLogGroup"
        Resource = aws_cloudwatch_log_group.image_builds.arn
      },
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "${aws_cloudwatch_log_group.image_builds.arn}:*"
      },
    ]
  })
}

resource "aws_iam_role" "runner_logs" {
  name               = "${var.name}-runner-logs"
  assume_role_policy = local.lambda_trust_policy
}

resource "aws_iam_role_policy" "runner_logs" {
  role = aws_iam_role.runner_logs.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
      Resource = "${aws_cloudwatch_log_group.runners.arn}:*"
    }]
  })
}

# The native Terraform resource in AWS provider 6.75 does not expose lifecycle hooks.
resource "aws_cloudformation_stack" "runner_image" {
  for_each = var.profiles
  name     = "${var.name}-${each.key}-image"

  template_body = jsonencode({
    Resources = {
      Image = {
        Type = "AWS::Lambda::MicrovmImage"
        Properties = {
          Name                     = "${var.name}-${each.key}"
          Description              = "Ephemeral ${each.value.provider} runner for ${each.key}"
          BaseImageArn             = "${local.lambda_arn_prefix}:aws:microvm-image:al2023-1"
          BaseImageVersion         = var.microvm_base_image_version
          BuildRoleArn             = aws_iam_role.image_build.arn
          AdditionalOsCapabilities = ["ALL"]
          CodeArtifact = {
            Uri = "s3://${aws_s3_object.runner[each.value.provider].bucket}/${aws_s3_object.runner[each.value.provider].key}"
          }
          CpuConfigurations       = [{ Architecture = "ARM_64" }]
          EgressNetworkConnectors = [local.internet_egress]
          EnvironmentVariables = [
            { Key = "RUNNER_PROVIDER", Value = each.value.provider },
            { Key = "RUNNER_IDLE_SECONDS", Value = tostring(each.value.idle_seconds) },
            { Key = "DOCKER_STORAGE_DRIVER", Value = each.value.storage_driver },
            { Key = "DOCKER_DNS", Value = each.value.docker_dns }
          ]
          Hooks = {
            Port = 9000
            MicrovmImageHooks = {
              Ready                 = "ENABLED"
              ReadyTimeoutInSeconds = 120
            }
            MicrovmHooks = {
              Run                 = "ENABLED"
              RunTimeoutInSeconds = 15
            }
          }
          Logging   = { CloudWatch = { LogGroup = aws_cloudwatch_log_group.image_builds.name } }
          Resources = [{ MinimumMemoryInMiB = each.value.memory_mib }]
        }
      }
    }
    Outputs = {
      ImageARN     = { Value = { Ref = "Image" } }
      ImageVersion = { Value = { "Fn::GetAtt" = ["Image", "LatestActiveImageVersion"] } }
    }
  })

  depends_on = [aws_iam_role_policy.image_build]
}
