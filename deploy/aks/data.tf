resource "azurerm_subnet" "database" {
  name                 = "postgres"
  resource_group_name  = local.group
  virtual_network_name = azurerm_virtual_network.this.name
  address_prefixes     = [cidrsubnet(local.network, 8, 16)]
  delegation {
    name = "postgres"
    service_delegation {
      name    = "Microsoft.DBforPostgreSQL/flexibleServers"
      actions = ["Microsoft.Network/virtualNetworks/subnets/join/action"]
    }
  }
}

resource "azurerm_subnet" "private" {
  name                 = "endpoints"
  resource_group_name  = local.group
  virtual_network_name = azurerm_virtual_network.this.name
  address_prefixes     = [cidrsubnet(local.network, 8, 17)]
}

resource "azurerm_private_dns_zone" "this" {
  for_each = {
    postgres = "${var.prefix}.postgres.database.azure.com"
    vault    = "privatelink.vaultcore.azure.net"
    redis    = "privatelink.redis.azure.net"
  }
  name                = each.value
  resource_group_name = local.group
}

resource "azurerm_private_dns_zone_virtual_network_link" "this" {
  for_each            = azurerm_private_dns_zone.this
  name                = var.prefix
  private_dns_zone_id = each.value.id
  virtual_network_id  = azurerm_virtual_network.this.id
}

resource "azurerm_postgresql_flexible_server" "primary" {
  name                              = "${var.prefix}-pg"
  resource_group_name               = local.group
  location                          = var.region
  version                           = "18"
  delegated_subnet_id               = azurerm_subnet.database.id
  private_dns_zone_id               = azurerm_private_dns_zone.this["postgres"].id
  public_network_access_enabled     = false
  administrator_login               = "denseadmin"
  administrator_password_wo         = var.dba_password
  administrator_password_wo_version = var.dba_revision
  sku_name                          = local.medium ? "GP_Standard_D8ds_v5" : "GP_Standard_D4ds_v5"
  storage_mb                        = local.medium ? 262144 : 131072
  backup_retention_days             = var.retention_days
  zone                              = "1"
  high_availability {
    mode                      = "ZoneRedundant"
    standby_availability_zone = "2"
  }
  maintenance_window {
    day_of_week  = 0
    start_hour   = 5
    start_minute = 0
  }
  lifecycle {
    prevent_destroy = true
    ignore_changes  = [zone, high_availability[0].standby_availability_zone]
  }
  depends_on = [azurerm_private_dns_zone_virtual_network_link.this]
}

resource "azurerm_postgresql_flexible_server_configuration" "postgres" {
  for_each  = { "azure.extensions" = "VECTOR,PGCRYPTO", "require_secure_transport" = "on" }
  name      = each.key
  server_id = azurerm_postgresql_flexible_server.primary.id
  value     = each.value
}

resource "azurerm_postgresql_flexible_server_database" "dense" {
  name      = "dense"
  server_id = azurerm_postgresql_flexible_server.primary.id
  lifecycle { prevent_destroy = true }
}

resource "azapi_resource" "redis" {
  type      = "Microsoft.Cache/redisEnterprise@2025-07-01"
  name      = "${var.prefix}-redis"
  location  = var.region
  parent_id = azurerm_resource_group.this.id
  body = {
    sku = { name = "Balanced_B5" }
    properties = {
      highAvailability    = "Enabled"
      minimumTlsVersion   = "1.2"
      publicNetworkAccess = "Disabled"
    }
  }
  response_export_values = ["properties.hostName"]
  lifecycle { prevent_destroy = true }
}

resource "azapi_resource" "redis_database" {
  type      = "Microsoft.Cache/redisEnterprise/databases@2025-07-01"
  name      = "default"
  parent_id = azapi_resource.redis.id
  body = {
    properties = {
      port                     = 10000
      clusteringPolicy         = "NoCluster"
      clientProtocol           = "Encrypted"
      accessKeysAuthentication = "Enabled"
      evictionPolicy           = "NoEviction"
    }
  }
  lifecycle { prevent_destroy = true }
}

resource "azurerm_private_endpoint" "this" {
  for_each = {
    vault = { id = azurerm_key_vault.runtime.id, group = "vault" }
    redis = { id = azapi_resource.redis.id, group = "redisEnterprise" }
  }
  name                = "${var.prefix}-${each.key}"
  location            = var.region
  resource_group_name = local.group
  subnet_id           = azurerm_subnet.private.id
  private_service_connection {
    name                           = each.key
    is_manual_connection           = false
    private_connection_resource_id = each.value.id
    subresource_names              = [each.value.group]
  }
  private_dns_zone_group {
    name                 = "default"
    private_dns_zone_ids = [azurerm_private_dns_zone.this[each.key].id]
  }
  depends_on = [azurerm_private_dns_zone_virtual_network_link.this, azapi_resource.redis_database]
}

resource "azurerm_management_lock" "data" {
  for_each = {
    postgres = azurerm_postgresql_flexible_server.primary.id
    vault    = azurerm_key_vault.runtime.id
    redis    = azapi_resource.redis.id
  }
  name       = "retain-${each.key}"
  scope      = each.value
  lock_level = "CanNotDelete"
  depends_on = [azurerm_private_endpoint.this, azurerm_postgresql_flexible_server_database.dense]
  lifecycle { prevent_destroy = true }
}
