terraform {
  required_version = ">= 1.11.0, < 2.0.0"
  required_providers {
    aws = { source = "hashicorp/aws", version = "= 6.75.0" }
  }
}

variable "prefix" { type = string }
variable "region" { type = string }
variable "admin_role_arn" { type = string }
variable "lb_policy_file" { type = string }
variable "strict" { type = bool }
variable "versions" {
  type = object({ kubernetes = string, cni = string, proxy = string, dns = string, node = string })
}
variable "redis" {
  type = object({ version_id = string, revision = number, strategy = string })
}

provider "aws" {
  region = var.region
}

# Pin this checkout, including both local modules, to one reviewed Git SHA.
variable "site" {
  type = object({
    domain        = string
    email         = string
    production    = optional(bool)
    replicas      = optional(number)
    monitor       = optional(object({ namespace = string, name = string, instance = string, release = string }))
    chart_version = optional(string)
    image_tag     = optional(string)
    image_digest  = optional(string)
  })
}

module "cloud" {
  source     = "../"
  monitoring = var.site.monitor != null
  prefix         = var.prefix
  region         = var.region
  admin_role_arn = var.admin_role_arn
  lb_policy_file = var.lb_policy_file
  strict         = var.strict
  versions       = var.versions
  redis          = var.redis
}

module "platform" {
  source  = "../../platform"
  binding = module.cloud.binding
  site    = var.site
}

output "operations" {
  value = module.cloud.operations
}

output "platform" {
  value = module.platform.artifacts
}
