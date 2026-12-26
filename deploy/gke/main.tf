data "google_project" "this" {
  project_id = var.project
}

resource "google_compute_network" "this" {
  project                 = var.project
  name                    = var.prefix
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "nodes" {
  project                  = var.project
  region                   = var.region
  name                     = var.prefix
  network                  = google_compute_network.this.id
  ip_cidr_range            = cidrsubnet(local.network, 4, 0)
  private_ip_google_access = true
  secondary_ip_range {
    range_name    = "pods"
    ip_cidr_range = cidrsubnet(local.network, 1, 1)
  }
  secondary_ip_range {
    range_name    = "services"
    ip_cidr_range = cidrsubnet(local.network, 4, 1)
  }
}

resource "google_compute_router" "this" {
  project = var.project
  region  = var.region
  name    = var.prefix
  network = google_compute_network.this.id
}

resource "google_compute_router_nat" "egress" {
  project                            = var.project
  region                             = var.region
  name                               = var.prefix
  router                             = google_compute_router.this.name
  nat_ip_allocate_option             = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat = "ALL_SUBNETWORKS_ALL_IP_RANGES"
}

resource "google_compute_global_address" "services" {
  project       = var.project
  name          = "${var.prefix}-services"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  address       = cidrhost(cidrsubnet(local.network, 4, 2), 0)
  prefix_length = 20
  network       = google_compute_network.this.id
}

resource "google_service_networking_connection" "private" {
  network                 = google_compute_network.this.id
  service                 = "servicenetworking.googleapis.com"
  reserved_peering_ranges = [google_compute_global_address.services.name]
}

resource "google_service_account" "node" {
  project    = var.project
  account_id = "${var.prefix}-node"
}

resource "google_project_iam_member" "node" {
  project = var.project
  role    = "roles/container.defaultNodeServiceAccount"
  member  = "serviceAccount:${google_service_account.node.email}"
}

locals {
  master_cidr = cidrsubnet(local.network, 12, 768)
}

resource "google_container_cluster" "this" {
  project             = var.project
  name                = var.prefix
  location            = var.region
  network             = google_compute_network.this.id
  subnetwork          = google_compute_subnetwork.nodes.id
  initial_node_count  = local.medium ? 2 : 1
  min_master_version  = var.kubernetes_version
  datapath_provider   = "ADVANCED_DATAPATH"
  deletion_protection = true
  release_channel { channel = "REGULAR" }
  ip_allocation_policy {
    cluster_secondary_range_name  = "pods"
    services_secondary_range_name = "services"
  }
  private_cluster_config {
    enable_private_nodes    = true
    enable_private_endpoint = true
    master_ipv4_cidr_block  = local.master_cidr
  }
  workload_identity_config { workload_pool = "${var.project}.svc.id.goog" }
  node_config {
    machine_type    = local.medium ? "e2-standard-8" : "e2-standard-4"
    service_account = google_service_account.node.email
    oauth_scopes    = ["https://www.googleapis.com/auth/cloud-platform"]
    tags            = ["${var.prefix}-node"]
    workload_metadata_config { mode = "GKE_METADATA" }
  }
  depends_on = [google_compute_router_nat.egress, google_project_iam_member.node]
}

resource "google_compute_firewall" "webhooks" {
  project       = var.project
  name          = "${var.prefix}-webhooks"
  network       = google_compute_network.this.name
  source_ranges = [local.master_cidr]
  target_tags   = ["${var.prefix}-node"]
  allow {
    protocol = "tcp"
    ports    = ["443", "10250"]
  }
}

resource "google_sql_database_instance" "primary" {
  project             = var.project
  name                = var.prefix
  region              = var.region
  database_version    = "POSTGRES_18"
  deletion_protection = true
  root_password_wo    = var.dba_password
  root_password_wo_version = var.dba_revision
  settings {
    edition                     = "ENTERPRISE"
    tier                        = local.medium ? "db-custom-4-15360" : "db-custom-2-7680"
    availability_type           = "REGIONAL"
    disk_type                   = "PD_SSD"
    disk_autoresize             = true
    deletion_protection_enabled = true
    ip_configuration {
      ipv4_enabled       = false
      private_network    = google_compute_network.this.id
      allocated_ip_range = google_compute_global_address.services.name
      ssl_mode           = "ENCRYPTED_ONLY"
      server_ca_mode     = "GOOGLE_MANAGED_INTERNAL_CA"
    }
    backup_configuration {
      enabled                        = true
      start_time                     = "03:00"
      point_in_time_recovery_enabled = true
      transaction_log_retention_days = 7
      backup_retention_settings {
        retained_backups = var.retention_days
        retention_unit   = "COUNT"
      }
    }
    maintenance_window {
      day  = 7
      hour = 5
    }
  }
  depends_on = [google_service_networking_connection.private]
}

# Only metadata and per-secret grants. Add versions through the private operator.
resource "google_secret_manager_secret" "runtime" {
  for_each  = local.keys
  project   = var.project
  secret_id = "${var.prefix}-${each.key}"
  replication {
    auto {}
  }
  lifecycle { prevent_destroy = true }
}

resource "google_secret_manager_secret_iam_member" "reader" {
  for_each  = google_secret_manager_secret.runtime
  project   = var.project
  secret_id = each.value.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "principal://iam.googleapis.com/projects/${data.google_project.this.number}/locations/global/workloadIdentityPools/${var.project}.svc.id.goog/subject/ns/dense/sa/runtime-reader"
  depends_on = [google_container_cluster.this]
}

output "operations" {
  value = {
    cluster     = google_container_cluster.this.name
    network     = google_compute_network.this.id
    range       = google_compute_global_address.services.name
    primary     = google_sql_database_instance.primary.private_ip_address
    redis_gib   = local.medium ? 10 : 5
    secret_ids  = { for k, s in google_secret_manager_secret.runtime : k => s.secret_id }
  }
}

output "binding" {
  value = {
    reader_annotations = {}
    store_json = jsonencode({ gcpsm = {
      projectID = var.project
      auth = { workloadIdentity = {
        clusterLocation   = var.region
        clusterName       = google_container_cluster.this.name
        serviceAccountRef = { name = "runtime-reader" }
      } }
    } })
    keys           = { for k, s in google_secret_manager_secret.runtime : k => s.secret_id }
    redis_host     = "" # Filled from the separately provisioned instance at install.
    redis_port     = 6378
    redis_ca       = "dense-redis-ca"
    lb_annotations = { "cloud.google.com/l4-rbs" = "enabled" }
  }
}
