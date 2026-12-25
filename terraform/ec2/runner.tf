data "aws_ami" "debian" {
  most_recent = true
  owners      = ["136693071363"] # Debian

  filter {
    name   = "name"
    values = ["debian-13-arm64-*"]
  }
}

resource "aws_iam_role" "runner" {
  name = local.group_name
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow", Action = "sts:AssumeRole", Principal = { Service = "ec2.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "runner" {
  role = aws_iam_role.runner.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow", Action = "lambda:InvokeFunction", Resource = aws_lambda_function.controller["worker"].arn
    }]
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
  name_prefix = "${local.group_name}-"
  image_id    = data.aws_ami.debian.id

  user_data = base64encode("#cloud-config\n${yamlencode({
    package_update = true
    packages       = ["awscli", "curl", "docker.io", "docker-cli", "dbus-user-session", "iptables", "jq", "rootlesskit", "slirp4netns", "uidmap"]
    users          = ["default", { name = "gha-docker", shell = "/usr/sbin/nologin" }]
    write_files = [
      {
        path        = "/usr/local/sbin/gha-ec2-runner"
        permissions = "0755"
        content     = file("${path.module}/runner.sh")
      },
      {
        path    = "/etc/systemd/system/gha-ec2-runner.service"
        content = file("${path.module}/gha-ec2-runner.service")
      },
      {
        path    = "/etc/systemd/user/gha-docker.service"
        content = file("${path.module}/gha-docker.service")
      },
      {
        path    = "/etc/default/gha-ec2-runner"
        content = <<-ENV
          AWS_REGION=${data.aws_region.current.region}
          WORKER_FUNCTION=${aws_lambda_function.controller["worker"].function_name}
          IDLE_SECONDS=${var.idle_seconds}
        ENV
      },
    ]
    runcmd = [
      # Jobs use the rootless daemon only.
      ["systemctl", "disable", "--now", "docker.service", "docker.socket"],
      ["systemctl", "--global", "enable", "gha-docker.service"],
      ["loginctl", "enable-linger", "gha-docker"],
      ["systemctl", "enable", "--now", "gha-ec2-runner.service"],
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
  max_size            = var.max_instances
  desired_capacity    = 0
  vpc_zone_identifier = var.public_subnet_ids

  # Balancing the zones would stop instances that run a job.
  suspended_processes = ["AZRebalance"]

  mixed_instances_policy {
    instances_distribution {
      on_demand_percentage_above_base_capacity = var.spot ? 0 : 100
      spot_allocation_strategy                 = "price-capacity-optimized"
    }
    launch_template {
      launch_template_specification {
        launch_template_id = aws_launch_template.runner.id
        version            = aws_launch_template.runner.latest_version
      }
      dynamic "override" {
        for_each = var.instance_types
        content {
          instance_type = override.value
        }
      }
    }
  }

  # The controller raises the capacity, and idle instances lower it.
  lifecycle {
    ignore_changes = [desired_capacity]
  }
}
