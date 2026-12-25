locals {
  group_name = "${var.name}-runners"
  group_arn  = "arn:${data.aws_partition.current.partition}:autoscaling:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:autoScalingGroup:*:autoScalingGroupName/${local.group_name}"

  # The scaler reads the queued jobs from GitHub, grows the group and replaces
  # silent instances. The worker answers the instances, which reach it with their
  # IAM role only.
  controllers = {
    scaler = {
      group_actions = ["autoscaling:SetDesiredCapacity", "autoscaling:TerminateInstanceInAutoScalingGroup"]
      table_actions = ["dynamodb:PutItem", "dynamodb:GetItem", "dynamodb:UpdateItem"]
    }
    worker = {
      group_actions = ["autoscaling:TerminateInstanceInAutoScalingGroup"]
      table_actions = ["dynamodb:GetItem", "dynamodb:UpdateItem", "dynamodb:DeleteItem"]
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
        Action   = each.value.group_actions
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

# The binary comes from the `go build` command of the README. Lambda requires
# the name bootstrap.
data "archive_file" "controller" {
  type             = "zip"
  source_file      = "${path.module}/../../build/bootstrap"
  output_path      = "${path.module}/../../build/lambda.zip"
  output_file_mode = "0755"
}

resource "aws_lambda_function" "controller" {
  for_each         = local.controllers
  function_name    = "${var.name}-${each.key}"
  role             = aws_iam_role.controller[each.key].arn
  runtime          = "provided.al2023"
  handler          = "bootstrap"
  architectures    = ["arm64"]
  filename         = data.archive_file.controller.output_path
  source_code_hash = data.archive_file.controller.output_base64sha256
  timeout          = 45
  memory_size      = 256

  environment {
    variables = {
      JOB_TABLE         = aws_dynamodb_table.jobs.name
      EC2_RUNNER_GROUP  = local.group_name
      EC2_RUNNER_WORKER = tostring(each.key == "worker")
      SCALER_CONFIG = jsonencode({
        routes = {
          for name, r in var.routes : name => {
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
            labels = ["self-hosted", "linux", "arm64", label]
            image  = image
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

locals {
  events = {
    pull              = { schedule = "rate(1 minute)", pattern = null }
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
  function_name = aws_lambda_function.controller["scaler"].arn # recreated with the function
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.scaler[each.key].arn
}
