locals {
  group_name = "${var.name}-runners"
  group_arn  = "arn:${data.aws_partition.current.partition}:autoscaling:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:autoScalingGroup:*:autoScalingGroupName/${local.group_name}"

  # The scaler receives the webhooks and wakes the group. The worker answers
  # the instance, which reaches it with its IAM role only.
  controllers = {
    scaler = {
      group_action  = "autoscaling:SetDesiredCapacity"
      table_actions = ["dynamodb:PutItem", "dynamodb:GetItem", "dynamodb:UpdateItem", "dynamodb:Scan"]
    }
    worker = {
      group_action  = "autoscaling:TerminateInstanceInAutoScalingGroup"
      table_actions = ["dynamodb:GetItem", "dynamodb:UpdateItem"]
    }
  }
}

resource "aws_dynamodb_table" "jobs" {
  name         = "${var.name}-jobs"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "id"

  attribute {
    name = "id"
    type = "S"
  }
  attribute {
    name = "pending"
    type = "S"
  }
  attribute {
    name = "next_attempt"
    type = "N"
  }
  global_secondary_index {
    name            = "pending-work"
    projection_type = "ALL"
    key_schema {
      attribute_name = "pending"
      key_type       = "HASH"
    }
    key_schema {
      attribute_name = "next_attempt"
      key_type       = "RANGE"
    }
  }
  ttl {
    attribute_name = "expires_at"
    enabled        = true
  }
}

resource "aws_cloudwatch_log_group" "controller" {
  for_each          = local.controllers
  name              = "/aws/lambda/${var.name}-${each.key}"
  retention_in_days = 14
}

resource "aws_iam_role" "controller" {
  for_each = local.controllers
  name     = "${var.name}-${each.key}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow", Action = "sts:AssumeRole", Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "controller" {
  for_each = local.controllers
  role     = aws_iam_role.controller[each.key].name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = each.value.table_actions
        Resource = aws_dynamodb_table.jobs.arn
      },
      {
        Effect   = "Allow"
        Action   = "dynamodb:Query"
        Resource = "${aws_dynamodb_table.jobs.arn}/index/pending-work"
      },
      {
        Effect   = "Allow"
        Action   = "secretsmanager:GetSecretValue"
        Resource = distinct([for r in values(var.routes) : r.secret_arn])
      },
      {
        Effect   = "Allow"
        Action   = "autoscaling:DescribeAutoScalingGroups"
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = each.value.group_action
        Resource = local.group_arn
      },
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "${aws_cloudwatch_log_group.controller[each.key].arn}:*"
      },
    ]
  })
}

resource "aws_lambda_function" "controller" {
  for_each      = local.controllers
  function_name = "${var.name}-${each.key}"
  role          = aws_iam_role.controller[each.key].arn
  package_type  = "Image"
  architectures = ["arm64"]
  image_uri     = var.lambda_image_uri
  timeout       = 45
  memory_size   = 256

  environment {
    variables = {
      JOB_TABLE         = aws_dynamodb_table.jobs.name
      EC2_RUNNER_GROUP  = local.group_name
      EC2_RUNNER_WORKER = tostring(each.key == "worker")
      SCALER_CONFIG = jsonencode({
        routes = {
          for name, r in var.routes : name => {
            provider        = "github"
            repositories    = r.repositories
            owners          = r.owners
            installation_id = r.installation_id
            runner_group_id = r.runner_group_id
            secret_arn      = r.secret_arn
            profiles        = keys(var.runner_images)
            default_profile = r.default_label
          }
        }
        profiles = {
          for label, image in var.runner_images : label => {
            provider = "github"
            labels   = ["self-hosted", "linux", "arm64", label]
            image    = image
          }
        }
      })
    }
  }

  lifecycle {
    precondition {
      condition     = alltrue([for r in values(var.routes) : r.default_label == "" || contains(keys(var.runner_images), r.default_label)])
      error_message = "default_label must be one of the labels of runner_images."
    }
  }

  depends_on = [aws_iam_role_policy.controller]
}

resource "aws_lambda_function_url" "webhook" {
  function_name      = aws_lambda_function.controller["scaler"].function_name
  authorization_type = "NONE"
}

locals {
  events = {
    retry             = { schedule = "rate(1 minute)", pattern = null }
    spot-interruption = { schedule = null, pattern = { source = ["aws.ec2"], detail-type = ["EC2 Spot Instance Interruption Warning"] } }
  }
}

resource "aws_cloudwatch_event_rule" "scaler" {
  for_each            = local.events
  name                = "${var.name}-${each.key}"
  schedule_expression = each.value.schedule
  event_pattern       = each.value.pattern == null ? null : jsonencode(each.value.pattern)
}

resource "aws_cloudwatch_event_target" "scaler" {
  for_each = local.events
  rule     = aws_cloudwatch_event_rule.scaler[each.key].name
  arn      = aws_lambda_function.controller["scaler"].arn
}

resource "aws_lambda_permission" "scaler" {
  for_each      = local.events
  statement_id  = each.key
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.controller["scaler"].function_name
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.scaler[each.key].arn
}

output "webhook_urls" {
  value = { for name in keys(var.routes) : name => "${aws_lambda_function_url.webhook.function_url}webhooks/${name}" }
}
