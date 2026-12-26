resource "azurerm_key_vault" "runtime" {
  name                          = "${var.prefix}-runtime"
  location                      = var.region
  resource_group_name           = local.group
  tenant_id                     = data.azurerm_client_config.this.tenant_id
  sku_name                      = "standard"
  rbac_authorization_enabled    = true
  purge_protection_enabled      = true
  soft_delete_retention_days    = 90
  public_network_access_enabled = false
  network_acls {
    default_action = "Deny"
    bypass         = "None"
  }
  lifecycle { prevent_destroy = true }
}

resource "azurerm_user_assigned_identity" "reader" {
  name                = "${var.prefix}-reader"
  location            = var.region
  resource_group_name = local.group
}

resource "azurerm_federated_identity_credential" "reader" {
  name                      = var.prefix
  user_assigned_identity_id = azurerm_user_assigned_identity.reader.id
  issuer                    = azurerm_kubernetes_cluster.this.oidc_issuer_url
  audience                  = ["api://AzureADTokenExchange"]
  subject                   = "system:serviceaccount:dense:runtime-reader"
}

resource "azurerm_role_assignment" "reader" {
  scope                = azurerm_key_vault.runtime.id
  role_definition_name = "Key Vault Secrets User"
  principal_id         = azurerm_user_assigned_identity.reader.principal_id
}

output "operations" {
  value = {
    cluster     = azurerm_kubernetes_cluster.this.name
    group       = local.group
    egress_ip   = azurerm_public_ip.nat.ip_address
    primary     = azurerm_postgresql_flexible_server.primary.fqdn
    redis       = azapi_resource.redis.output.properties.hostName
    vault       = azurerm_key_vault.runtime.vault_uri
    secret_ids  = { for k in local.keys : k => k }
  }
}

output "binding" {
  value = {
    reader_annotations = {
      "azure.workload.identity/client-id" = azurerm_user_assigned_identity.reader.client_id
      "azure.workload.identity/tenant-id" = data.azurerm_client_config.this.tenant_id
    }
    store_json = jsonencode({ azurekv = {
      authType          = "WorkloadIdentity"
      vaultUrl          = azurerm_key_vault.runtime.vault_uri
      tenantId          = data.azurerm_client_config.this.tenant_id
      serviceAccountRef = { name = "runtime-reader" }
    } })
    keys           = { for k in local.keys : k => k }
    redis_host     = azapi_resource.redis.output.properties.hostName
    redis_port     = 10000
    redis_ca       = ""
    lb_annotations = { "service.beta.kubernetes.io/azure-load-balancer-health-probe-request-path" = "/healthz" }
  }
}
