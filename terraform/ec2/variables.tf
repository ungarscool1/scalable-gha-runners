variable "name" {
  type        = string
  default     = "scalable-actions-ec2"
  description = "Prefix for AWS resources."

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{0,30}$", var.name))
    error_message = "Use 1–31 lowercase letters, digits or hyphens, beginning with a letter."
  }
}

variable "vpc_id" {
  type        = string
  description = "VPC for the dedicated CI instances."
}

variable "public_subnet_ids" {
  type        = set(string)
  description = "Subnets in the VPC with an internet gateway route for the runner."
}

variable "lambda_image_uri" {
  type        = string
  description = "Digest-pinned controller image in ECR."

  validation {
    condition     = can(regex("^[^/]+/.+@sha256:[a-f0-9]{64}$", var.lambda_image_uri))
    error_message = "Provide an image URI pinned by digest."
  }
}

variable "runner_image_uri" {
  type        = string
  description = "Digest-pinned ARM64 GitHub runner image."

  validation {
    condition     = can(regex("^[^/]+/.+@sha256:[a-f0-9]{64}$", var.runner_image_uri))
    error_message = "Provide a full image URI pinned by digest."
  }
}

variable "runner_registry_parameter_name" {
  type        = string
  default     = null
  description = "Optional absolute path to a SecureString encrypted with aws/ssm. The JSON value contains username and password for a pull-only registry account."

  validation {
    condition     = var.runner_registry_parameter_name == null || can(regex("^(/[A-Za-z0-9_.-]+)+$", var.runner_registry_parameter_name))
    error_message = "Use an absolute SSM parameter path, such as /ci/runner/registry."
  }
}

variable "github" {
  type = object({
    repository      = string
    repository_id   = number
    installation_id = number
    secret_arn      = string
    runner_group_id = optional(number, 1)
    label           = optional(string, "ec2-docker-github")
    extra_labels    = optional(set(string), [])
    default_profile = optional(bool, false)
  })

  validation {
    condition = (
      can(regex("^[a-z0-9_.-]+/[a-z0-9_.-]+$", var.github.repository)) &&
      var.github.repository_id > 0 && var.github.installation_id > 0 && var.github.runner_group_id > 0 &&
      alltrue([for label in setunion(toset([var.github.label]), var.github.extra_labels) :
      can(regex("^[a-z0-9][a-z0-9-]{0,39}$", label))])
    )
    error_message = "Provide a lowercase owner/repository, valid GitHub IDs and lowercase labels."
  }
}

variable "instance_type" {
  type        = string
  default     = "c7g.large"
  description = "ARM64 On-Demand EC2 size."
}

variable "root_volume_gib" {
  type        = number
  default     = 50
  description = "Size of the disposable gp3 volume."
}

variable "idle_seconds" {
  type        = number
  default     = 600
  description = "Time the worker must see an empty queue before requesting scale down."

  validation {
    condition     = var.idle_seconds >= 60 && floor(var.idle_seconds) == var.idle_seconds
    error_message = "Provide a whole number of seconds of at least 60."
  }
}
