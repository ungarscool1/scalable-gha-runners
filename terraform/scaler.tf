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

resource "aws_iam_role" "lambda" {
  name               = "${var.name}-lambda"
  assume_role_policy = local.lambda_trust_policy
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.name}"
  retention_in_days = 14
}

resource "aws_iam_role_policy" "lambda" {
  name = var.name
  role = aws_iam_role.lambda.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["dynamodb:PutItem", "dynamodb:GetItem", "dynamodb:UpdateItem", "dynamodb:Scan"]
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
        Action   = ["lambda:RunMicrovm", "lambda:TerminateMicrovm"]
        Resource = [for image in values(aws_cloudformation_stack.runner_image) : image.outputs["ImageARN"]]
      },
      {
        Effect   = "Allow"
        Action   = "lambda:PassNetworkConnector"
        Resource = "*"
      },
      {
        Effect    = "Allow"
        Action    = "iam:PassRole"
        Resource  = aws_iam_role.runner_logs.arn
        Condition = { StringEquals = { "iam:PassedToService" = "lambda.amazonaws.com" } }
      },
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "${aws_cloudwatch_log_group.lambda.arn}:*"
      },
    ]
  })
}

resource "aws_lambda_function" "scaler" {
  function_name                  = var.name
  role                           = aws_iam_role.lambda.arn
  package_type                   = "Image"
  architectures                  = ["arm64"]
  image_uri                      = var.lambda_image_uri
  timeout                        = 45
  memory_size                    = 256
  reserved_concurrent_executions = var.lambda_reserved_concurrency

  environment {
    variables = {
      JOB_TABLE = aws_dynamodb_table.jobs.name
      SCALER_CONFIG = jsonencode({
        routes = var.routes
        profiles = {
          for name, p in var.profiles : name => {
            provider          = p.provider
            labels            = sort(tolist(setunion(toset([name]), p.labels, p.provider == "github" ? toset(["self-hosted", "linux", "arm64"]) : toset([]))))
            image_arn         = aws_cloudformation_stack.runner_image[name].outputs["ImageARN"]
            image_version     = aws_cloudformation_stack.runner_image[name].outputs["ImageVersion"]
            ingress_connector = local.no_ingress
            egress_connector  = coalesce(p.egress_connector, local.internet_egress)
            log_group         = aws_cloudwatch_log_group.runners.name
            execution_role    = aws_iam_role.runner_logs.arn
            maximum_seconds   = p.max_seconds
            max_concurrent    = p.max_concurrent
          }
        }
      })
    }
  }

  lifecycle {
    precondition {
      condition = alltrue(flatten([
        for r in values(var.routes) : [
          for name in r.profiles : try(var.profiles[name].provider == r.provider, false)
        ]
      ]))
      error_message = "Each route must reference existing profiles for the same provider."
    }
  }

  depends_on = [aws_iam_role_policy.lambda, aws_iam_role_policy.runner_logs]
}

resource "aws_lambda_function_url" "scaler" {
  function_name      = aws_lambda_function.scaler.function_name
  authorization_type = "NONE"
}

resource "aws_cloudwatch_event_rule" "retry" {
  name                = "${var.name}-retry"
  schedule_expression = "rate(1 minute)"
}

resource "aws_cloudwatch_event_target" "retry" {
  rule = aws_cloudwatch_event_rule.retry.name
  arn  = aws_lambda_function.scaler.arn
}

resource "aws_lambda_permission" "retry" {
  statement_id  = "RetryPendingMicrovmWork"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.scaler.function_name
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.retry.arn
}

output "webhook_urls" {
  value = { for name in keys(var.routes) : name => "${aws_lambda_function_url.scaler.function_url}webhooks/${name}" }
}
