terraform {
  required_version = ">= 1.11.0, < 2.0.0"
  required_providers {
    google = { source = "hashicorp/google", version = "= 8.12.0" }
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

variable "project" {
  type = string
}

variable "region" {
  type = string
  validation {
    condition     = can(regex("^[a-z]+-[a-z]+[0-9]$", var.region))
    error_message = "Use a GCP region supporting all three services."
  }
}

variable "kubernetes_version" {
  type = string
  validation {
    condition     = can(regex("^1[.](3[4-9]|4[0-9])[.][0-9]+-gke[.][0-9]+$", var.kubernetes_version))
    error_message = "Pin an available regional REGULAR channel build."
  }
}
