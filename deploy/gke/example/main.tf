terraform {
  required_version = ">= 1.11.0, < 2.0.0"
  required_providers {
    google = { source = "hashicorp/google", version = "= 8.12.0" }
  }
}

variable "project" { type = string }
variable "prefix" { type = string }
variable "region" { type = string }
variable "kubernetes_version" { type = string }
variable "dba_password" {
  type      = string
  sensitive = true
  ephemeral = true
}

variable "dba_revision" {
  type    = number
  default = 1
  validation {
    condition     = var.dba_revision >= 1 && floor(var.dba_revision) == var.dba_revision
    error_message = "Use a positive password revision."
  }
}

provider "google" {
  project = var.project
  region  = var.region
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
  project            = var.project
  prefix             = var.prefix
  region             = var.region
  kubernetes_version = var.kubernetes_version
  dba_password       = var.dba_password
  dba_revision       = var.dba_revision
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
