terraform {
  required_version = ">= 1.6"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
}

data "aws_partition" "current" {}
data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

data "aws_ami" "debian" {
  most_recent = true
  owners      = ["136693071363"]

  filter {
    name   = "name"
    values = ["debian-13-arm64-*"]
  }

  filter {
    name   = "architecture"
    values = ["arm64"]
  }
}

locals {
  group_name = "${var.name}-runners"
  group_arn  = "arn:${data.aws_partition.current.partition}:autoscaling:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:autoScalingGroup:*:autoScalingGroupName/${local.group_name}"
  config = jsonencode({
    routes = {
      github = {
        provider        = "github"
        repositories    = { (var.github.repository) = var.github.repository_id }
        installation_id = var.github.installation_id
        secret_arn      = var.github.secret_arn
        runner_group_id = var.github.runner_group_id
        profiles        = [var.github.label]
        default_profile = var.github.default_profile ? var.github.label : ""
      }
    }
    profiles = {
      (var.github.label) = {
        provider = "github"
        labels   = sort(tolist(setunion(toset(["self-hosted", "linux", "arm64", var.github.label]), var.github.extra_labels)))
      }
    }
  })
}

resource "aws_dynamodb_table" "wake" {
  name         = "${var.name}-wake"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "id"

  attribute {
    name = "id"
    type = "S"
  }
}

resource "aws_cloudwatch_log_group" "controller" {
  for_each          = toset(["scaler", "worker"])
  name              = "/aws/lambda/${var.name}-${each.key}"
  retention_in_days = 14
}

resource "aws_iam_role" "controller" {
  for_each = aws_cloudwatch_log_group.controller
  name     = "${var.name}-${each.key}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "controller" {
  for_each = aws_iam_role.controller
  role     = each.value.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat([
      { Effect = "Allow", Action = "secretsmanager:GetSecretValue", Resource = var.github.secret_arn },
      { Effect = "Allow", Action = "autoscaling:DescribeAutoScalingGroups", Resource = "*" },
      {
        Effect   = "Allow"
        Action   = each.key == "scaler" ? "autoscaling:SetDesiredCapacity" : "autoscaling:TerminateInstanceInAutoScalingGroup"
        Resource = local.group_arn
      },
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "${aws_cloudwatch_log_group.controller[each.key].arn}:*"
      },
      ], each.key == "scaler" ? [
      { Effect = "Allow", Action = "dynamodb:UpdateItem", Resource = aws_dynamodb_table.wake.arn }
    ] : [])
  })
}

resource "aws_lambda_function" "controller" {
  for_each       = aws_iam_role.controller
  function_name = each.value.name
  role          = each.value.arn
  package_type  = "Image"
  architectures = ["arm64"]
  image_uri     = var.lambda_image_uri
  timeout       = 45
  memory_size   = 256

  environment {
    variables = {
      SCALER_CONFIG     = local.config
      EC2_RUNNER_GROUP  = local.group_name
      EC2_RUNNER_WORKER = tostring(each.key == "worker")
      JOB_TABLE         = aws_dynamodb_table.wake.name
    }
  }

  depends_on = [aws_iam_role_policy.controller]
}

resource "aws_lambda_function_url" "webhook" {
  function_name      = aws_lambda_function.controller["scaler"].function_name
  authorization_type = "NONE"
}

resource "aws_cloudwatch_event_rule" "reconcile" {
  name                = "${var.name}-reconcile"
  schedule_expression = "rate(1 minute)"
}

resource "aws_cloudwatch_event_target" "reconcile" {
  rule = aws_cloudwatch_event_rule.reconcile.name
  arn  = aws_lambda_function.controller["scaler"].arn
}

resource "aws_lambda_permission" "reconcile" {
  statement_id  = "ReconcileGitHubQueue"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.controller["scaler"].function_name
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.reconcile.arn
}

resource "aws_iam_role" "runner" {
  name = local.group_name
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "ec2.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "runner" {
  role = aws_iam_role.runner.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat([
      { Effect = "Allow", Action = "lambda:InvokeFunction", Resource = aws_lambda_function.controller["worker"].arn },
      ], var.runner_registry_parameter_name == null ? [] : [
      {
        Effect   = "Allow"
        Action   = "ssm:GetParameter"
        Resource = "arn:${data.aws_partition.current.partition}:ssm:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:parameter${var.runner_registry_parameter_name}"
      }
    ])
  })
}

resource "aws_iam_instance_profile" "runner" {
  name = local.group_name
  role = aws_iam_role.runner.name
}

resource "aws_security_group" "runner" {
  name        = local.group_name
  description = "Outbound GitHub Actions runner traffic"
  vpc_id      = var.vpc_id

  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }
}

resource "aws_launch_template" "runner" {
  name_prefix   = "${local.group_name}-"
  image_id      = data.aws_ami.debian.id
  instance_type = var.instance_type
  user_data     = base64encode("#cloud-config\n${yamlencode({
    package_update = true
    packages       = ["awscli", "ca-certificates", "curl", "docker.io", "docker-cli", "iptables", "jq", "rootlesskit", "slirp4netns", "uidmap"]
    write_files = [
      {
        path        = "/usr/local/sbin/gha-ec2-runner"
        permissions = "0755"
        content     = file("${path.module}/runner.sh")
      },
      {
        path        = "/etc/gha-ec2-runner.json"
        permissions = "0600"
        content = jsonencode({
          region          = data.aws_region.current.region
          worker          = aws_lambda_function.controller["worker"].function_name
          image           = var.runner_image_uri
          registry_parameter = var.runner_registry_parameter_name
          idle_seconds    = var.idle_seconds
        })
      },
      {
        path = "/etc/systemd/system/gha-ec2-runner.service"
        content = <<-UNIT
          [Unit]
          Description=GitHub Actions JIT runner
          Wants=network-online.target
          After=network-online.target

          [Service]
          ExecStart=/usr/local/sbin/gha-ec2-runner
          Restart=on-failure
          RestartSec=15
          RuntimeDirectory=gha-ec2-runner
          RuntimeDirectoryMode=0700

          [Install]
          WantedBy=multi-user.target
        UNIT
      }
    ]
    runcmd = [
      ["systemctl", "disable", "--now", "docker.service", "docker.socket"],
      ["systemctl", "daemon-reload"],
      ["systemctl", "enable", "--now", "gha-ec2-runner.service"]
    ]
  })}")

  iam_instance_profile {
    name = aws_iam_instance_profile.runner.name
  }

  metadata_options {
    http_tokens                 = "required"
    http_protocol_ipv6          = "disabled"
    http_put_response_hop_limit = 1
  }

  network_interfaces {
    associate_public_ip_address = true
    delete_on_termination       = true
    security_groups             = [aws_security_group.runner.id]
  }

  block_device_mappings {
    device_name = data.aws_ami.debian.root_device_name
    ebs {
      volume_type           = "gp3"
      volume_size           = var.root_volume_gib
      encrypted             = true
      delete_on_termination = true
    }
  }

  depends_on = [aws_iam_role_policy.runner]
}

resource "aws_autoscaling_group" "runner" {
  name                = local.group_name
  min_size            = 0
  max_size            = 1
  desired_capacity    = 0
  vpc_zone_identifier = var.public_subnet_ids

  launch_template {
    id      = aws_launch_template.runner.id
    version = tostring(aws_launch_template.runner.latest_version)
  }

  lifecycle {
    ignore_changes = [desired_capacity]
  }
}

output "webhook_url" {
  value = "${aws_lambda_function_url.webhook.function_url}webhooks/github"
}

output "debian_ami_id" {
  value = data.aws_ami.debian.id
}
