terraform {
  required_version = ">= 1.11.0, < 2.0.0"
  required_providers {
    aws = { source = "hashicorp/aws", version = "= 6.75.0" }
  }
}

variable "prefix" {
  type = string
  validation {
    condition     = can(regex("^dm-[a-z0-9]{5,12}$", var.prefix))
    error_message = "Choose a unique dm- prefix followed by 5–12 lowercase letters or digits."
  }
}

variable "network_octet" {
  type    = number
  default = 42
  validation {
    condition     = var.network_octet >= 1 && var.network_octet <= 254 && floor(var.network_octet) == var.network_octet
    error_message = "Reserve a free 10.<octet>.0.0/16 range."
  }
}

variable "size" {
  type    = string
  default = "small"
  validation {
    condition     = contains(["small", "medium"], var.size)
    error_message = "Select small or medium."
  }
}

variable "retention_days" {
  type    = number
  default = 14
  validation {
    condition     = contains([7, 14, 28], var.retention_days)
    error_message = "Retain backups for 7, 14 or 28 days."
  }
}

variable "monitoring" {
  type    = bool
  default = false
}

locals {
  network = "10.${var.network_octet}.0.0/16"
  medium  = var.size == "medium"
  keys    = toset(concat(["postgres-dsn", "embedding-key", "control-token", "redis-password"], var.monitoring ? ["token"] : []))
}

variable "region" {
  type = string
  validation {
    condition     = can(regex("^[a-z]{2}-[a-z]+-[0-9]$", var.region))
    error_message = "Use a commercial AWS region with three standard AZs."
  }
}

variable "admin_role_arn" {
  type = string
  validation {
    condition     = can(regex("^arn:aws:iam::[0-9]{12}:role/.+$", var.admin_role_arn))
    error_message = "Provide the ARN of the private operator role."
  }
}

variable "lb_policy_file" {
  type = string
  validation {
    condition     = filesha256(var.lb_policy_file) == "9b0312b44e72f940570984b72d4f28b964dc8526cbb5ddd58033a5e8541a6b3d"
    error_message = "Use the exact upstream Load Balancer Controller v3.8.0 IAM policy."
  }
}

variable "strict" {
  type        = bool
  description = "Set true only after installing the system and workload policies."
}

variable "versions" {
  type = object({ kubernetes = string, cni = string, proxy = string, dns = string, node = string })
  validation {
    condition = (
      can(regex("^1[.]3[4-9]$", var.versions.kubernetes)) &&
      can(regex("^1[.]3[4-9][.][0-9]+-[0-9]{8}$", var.versions.node)) &&
      startswith(var.versions.node, "${var.versions.kubernetes}.") &&
      alltrue([for v in [var.versions.cni, var.versions.proxy, var.versions.dns] : can(regex("^v[0-9]+[.][0-9]+[.][0-9]+-eksbuild[.][0-9]+$", v))])
    )
    error_message = "Pin compatible EKS, AL2023 and EKS add-on releases."
  }
}

variable "redis" {
  type = object({ version_id = string, revision = number, strategy = string })
  validation {
    condition = (
      can(regex("^[A-Za-z0-9-]{32,64}$", var.redis.version_id)) &&
      var.redis.revision >= 1 && floor(var.redis.revision) == var.redis.revision &&
      contains(["ROTATE", "SET"], var.redis.strategy)
    )
    error_message = "Use an exact Secrets Manager version, positive revision and ROTATE or SET."
  }
}
