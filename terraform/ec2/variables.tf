variable "name" {
  type        = string
  default     = "scalable-actions-ec2"
  description = "Prefix for AWS resources."

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{0,30}$", var.name))
    error_message = "Use a lowercase name of 1–31 letters, digits and hyphens."
  }
}

variable "runner_images" {
  type        = map(string)
  description = "Runner image of each runs-on label. The registry must allow anonymous pulls."

  validation {
    condition = length(var.runner_images) > 0 && alltrue([
      for label, image in var.runner_images :
      can(regex("^[a-z0-9][a-z0-9.-]{0,39}$", label)) && can(regex("^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+[:@][A-Za-z0-9._:-]+$", image))
    ])
    error_message = "Use lowercase labels and full image references with a tag or a digest."
  }
}

variable "routes" {
  type = map(object({
    repositories    = optional(map(number), {})
    owners          = optional(set(string), [])
    installation_id = number
    runner_group_id = optional(number, 1)
    secret_arn      = string
    default_label   = optional(string, "")
  }))
  description = "One route per GitHub App. default_label also serves jobs that name no label of runner_images, such as a bare self-hosted."

  validation {
    condition = length(var.routes) > 0 && alltrue([
      for name, r in var.routes : can(regex("^[a-z0-9][a-z0-9-]{0,39}$", name)) &&
      length(r.repositories) + length(r.owners) > 0 &&
      alltrue([for owner in r.owners : can(regex("^[a-z0-9][a-z0-9-]{0,38}$", owner))]) &&
      alltrue([for repo, id in r.repositories : id > 0 && can(regex("^[a-z0-9_.-]+/[a-z0-9_.-]+$", repo))]) &&
      r.installation_id > 0 && r.runner_group_id > 0
    ])
    error_message = "Use lowercase owners or owner/repository keys with their IDs, and provide an installation and a runner group."
  }
}

variable "vpc_id" {
  type        = string
  description = "VPC of the runner instance."
}

variable "public_subnet_ids" {
  type        = set(string)
  description = "Subnets of the VPC with an internet gateway route."
}

variable "instance_types" {
  type        = list(string)
  default     = ["c7g.large", "c6g.large", "c8g.large", "m7g.large", "m6g.large"]
  description = "ARM64 sizes the group may start. Several types make Spot capacity easier to find. On-Demand tries them in order."

  validation {
    condition     = length(var.instance_types) > 0
    error_message = "Provide at least one instance type."
  }
}

variable "max_instances" {
  type        = number
  default     = 1
  description = "Number of jobs that may run at the same time, each on its own instance."

  validation {
    condition     = var.max_instances >= 1 && floor(var.max_instances) == var.max_instances
    error_message = "Use a whole number of at least 1."
  }
}

variable "spot" {
  type        = bool
  default     = true
  description = "Use Spot capacity. AWS may reclaim the instance, which fails the running job."
}

variable "root_volume_gib" {
  type        = number
  default     = 50
  description = "Size of the disposable gp3 volume."
}

variable "idle_seconds" {
  type        = number
  default     = 600
  description = "Time without a job before the last instance terminates. The others leave after two minutes."

  validation {
    condition     = var.idle_seconds >= 60 && floor(var.idle_seconds) == var.idle_seconds
    error_message = "Use a whole number of seconds of at least 60."
  }
}
