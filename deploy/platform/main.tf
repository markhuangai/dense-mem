terraform {
  required_version = ">= 1.11.0, < 2.0.0"
}

# No Kubernetes provider or secret values. Apply these nonsecret declarations
# from a private runner in dependency order after the cluster exists.
variable "binding" {
  type = object({
    reader_annotations = map(string)
    store_json         = string
    keys               = map(string)
    redis_host         = string
    redis_port         = number
    redis_ca           = string
    lb_annotations     = map(string)
  })
}

variable "site" {
  type = object({
    domain     = string
    email      = string
    production = optional(bool, false)
    replicas   = optional(number, 2)
    monitor = optional(object({
      namespace = string
      name      = string
      instance  = string
      release   = string
    }))
    chart_version = optional(string, "0.1.0")
    image_tag     = optional(string, "v2.9.9")
    image_digest  = optional(string, "sha256:4b7f78b3907edba340b86f0e9580049dac0462dafa6f006dbd2cfb5695c7497f")
  })
  validation {
    condition = (
      can(regex("^[a-z0-9][a-z0-9.-]+[.][a-z]{2,63}$", var.site.domain)) &&
      length(var.site.domain) <= 253 &&
      can(regex("^[^@ ]+@[^@ ]+[.][^@ ]+$", var.site.email)) &&
      contains([2, 3, 4, 5, 6], var.site.replicas) &&
      can(regex("^[0-9]+[.][0-9]+[.][0-9]+$", var.site.chart_version)) &&
      can(regex("^v[0-9]+[.][0-9]+[.][0-9]+$", var.site.image_tag)) &&
      can(regex("^sha256:[a-f0-9]{64}$", var.site.image_digest))
    )
    error_message = "Supply a public FQDN, ACME contact, 2–6 replicas and pinned chart and image."
  }
}

locals {
  monitor = var.site.monitor
  keys = merge({
    dense-runtime = ["postgres-dsn", "embedding-key", "control-token", "redis-password"]
  }, local.monitor == null ? {} : { dense-scrape = ["token"] })
  reader = {
    apiVersion = "v1"
    kind       = "ServiceAccount"
    metadata   = { name = "runtime-reader", namespace = "dense", annotations = var.binding.reader_annotations }
    automountServiceAccountToken = false
  }
  store = {
    apiVersion = "external-secrets.io/v1"
    kind       = "SecretStore"
    metadata   = { name = "runtime", namespace = "dense" }
    spec       = { provider = jsondecode(var.binding.store_json) }
  }
  secrets = [for name, keys in local.keys : {
    apiVersion = "external-secrets.io/v1"
    kind       = "ExternalSecret"
    metadata   = { name = name, namespace = "dense" }
    spec = {
      refreshInterval = "5m"
      secretStoreRef  = { name = "runtime", kind = "SecretStore" }
      target          = { name = name, creationPolicy = "Owner" }
      data            = [for key in keys : { secretKey = key, remoteRef = { key = var.binding.keys[key] } }]
    }
  }]
  issuer = var.site.production ? "public" : "staging"
  acme = {
    apiVersion = "cert-manager.io/v1"
    kind       = "Issuer"
    metadata   = { name = local.issuer, namespace = "dense" }
    spec = {
      acme = {
        email  = var.site.email
        server = var.site.production ? "https://acme-v02.api.letsencrypt.org/directory" : "https://acme-staging-v02.api.letsencrypt.org/directory"
        privateKeySecretRef = { name = "acme-${local.issuer}" }
        solvers = [{ http01 = { ingress = {
          serviceType      = "ClusterIP"
          ingressClassName = "traefik"
          ingressTemplate = { metadata = {
            annotations = { "traefik.ingress.kubernetes.io/router.entrypoints" = "web" }
          } }
          podTemplate = { metadata = { labels = { "dense-mem.io/http01" = "true" } } }
        } } }]
      }
    }
  }
  tls_name = "dense-tls-${local.issuer}"
  certificate = {
    apiVersion = "cert-manager.io/v1"
    kind       = "Certificate"
    metadata   = { name = local.tls_name, namespace = "dense" }
    spec = {
      secretName = local.tls_name
      issuerRef  = { name = local.issuer, kind = "Issuer" }
      dnsNames   = [var.site.domain]
      privateKey = { rotationPolicy = "Always" }
    }
  }
}

output "artifacts" {
  value = {
    secrets       = { apiVersion = "v1", kind = "List", items = concat([local.reader, local.store], local.secrets) }
    certificates  = { apiVersion = "v1", kind = "List", items = [local.acme, local.certificate] }
    gateway       = { service = { annotations = var.binding.lb_annotations } }
    chart_version = var.site.chart_version
    replicas      = var.site.replicas
    values = {
      image = { tag = var.site.image_tag, digest = var.site.image_digest }
      redis = { host = var.binding.redis_host, port = var.binding.redis_port, caConfigMap = var.binding.redis_ca }
      ingress = { host = var.site.domain, tlsSecret = local.tls_name, enabled = false }
      peers = {
        gateways = [{ namespace = "edge", name = "traefik", instance = "edge" }]
        monitors = local.monitor == null ? [] : [{
          namespace = local.monitor.namespace, name = local.monitor.name, instance = local.monitor.instance
        }]
      }
      settings       = { telemetry = { enabled = local.monitor != null } }
      serviceMonitor = { enabled = local.monitor != null, release = local.monitor == null ? "prometheus" : local.monitor.release }
    }
  }
}
