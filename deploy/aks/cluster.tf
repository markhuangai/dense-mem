data "azurerm_client_config" "this" {}

resource "azurerm_resource_group" "this" {
  name     = var.prefix
  location = var.region
  lifecycle { prevent_destroy = true }
}

locals {
  group = azurerm_resource_group.this.name
}

# Do not advertise the overlay and service blocks as VNet routes.
resource "azurerm_virtual_network" "this" {
  name                = var.prefix
  location            = var.region
  resource_group_name = local.group
  address_space       = [cidrsubnet(local.network, 2, 0)]
}

resource "azurerm_subnet" "nodes" {
  name                 = "nodes"
  resource_group_name  = local.group
  virtual_network_name = azurerm_virtual_network.this.name
  address_prefixes     = [cidrsubnet(local.network, 4, 0)]
}

resource "azurerm_public_ip" "nat" {
  name                = "${var.prefix}-egress"
  resource_group_name = local.group
  location            = var.region
  allocation_method   = "Static"
  sku                 = "Standard"
}

resource "azurerm_nat_gateway" "this" {
  name                = var.prefix
  resource_group_name = local.group
  location            = var.region
  sku_name            = "Standard"
}

resource "azurerm_nat_gateway_public_ip_association" "this" {
  nat_gateway_id       = azurerm_nat_gateway.this.id
  public_ip_address_id = azurerm_public_ip.nat.id
}

resource "azurerm_subnet_nat_gateway_association" "nodes" {
  subnet_id      = azurerm_subnet.nodes.id
  nat_gateway_id = azurerm_nat_gateway.this.id
  depends_on     = [azurerm_nat_gateway_public_ip_association.this]
}

resource "azurerm_user_assigned_identity" "cluster" {
  name                = "${var.prefix}-cluster"
  location            = var.region
  resource_group_name = local.group
}

resource "azurerm_role_assignment" "nodes" {
  scope                = azurerm_subnet.nodes.id
  role_definition_name = "Network Contributor"
  principal_id         = azurerm_user_assigned_identity.cluster.principal_id
}

resource "azurerm_kubernetes_cluster" "this" {
  name                             = var.prefix
  location                         = var.region
  resource_group_name              = local.group
  dns_prefix                       = var.prefix
  kubernetes_version               = var.kubernetes_version
  sku_tier                         = "Standard"
  private_cluster_enabled          = true
  local_account_disabled           = true
  role_based_access_control_enabled = true
  oidc_issuer_enabled              = true
  workload_identity_enabled        = true
  azure_active_directory_role_based_access_control {
    azure_rbac_enabled = true
    tenant_id          = data.azurerm_client_config.this.tenant_id
  }
  identity {
    type         = "UserAssigned"
    identity_ids = [azurerm_user_assigned_identity.cluster.id]
  }
  node_provisioning_profile { mode = "Manual" }
  default_node_pool {
    name           = "system"
    vm_size        = local.medium ? "Standard_D8s_v5" : "Standard_D4s_v5"
    node_count     = local.medium ? 6 : 3
    zones          = ["1", "2", "3"]
    vnet_subnet_id = azurerm_subnet.nodes.id
    os_sku         = "Ubuntu2404"
  }
  network_profile {
    network_plugin      = "azure"
    network_plugin_mode = "overlay"
    network_data_plane  = "cilium"
    network_policy      = "cilium"
    load_balancer_sku   = "standard"
    outbound_type       = "userAssignedNATGateway"
    pod_cidr            = cidrsubnet(local.network, 1, 1)
    service_cidr        = cidrsubnet(local.network, 4, 4)
    dns_service_ip      = cidrhost(cidrsubnet(local.network, 4, 4), 10)
  }
  depends_on = [azurerm_role_assignment.nodes, azurerm_subnet_nat_gateway_association.nodes]
}

resource "azurerm_role_assignment" "operator" {
  for_each = toset(["Azure Kubernetes Service Cluster User Role", "Azure Kubernetes Service RBAC Cluster Admin"])
  scope                = azurerm_kubernetes_cluster.this.id
  role_definition_name = each.value
  principal_id         = var.admin_group
}
