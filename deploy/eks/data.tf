resource "aws_db_subnet_group" "this" {
  name       = var.prefix
  subnet_ids = local.private_ids
}

resource "aws_db_parameter_group" "this" {
  name   = "${var.prefix}-pg18"
  family = "postgres18"
  parameter {
    name  = "rds.force_ssl"
    value = "1"
  }
}

resource "aws_db_instance" "primary" {
  identifier                    = var.prefix
  engine                        = "postgres"
  engine_version                = "18"
  instance_class                = local.medium ? "db.m6g.xlarge" : "db.m6g.large"
  username                      = "denseadmin"
  manage_master_user_password   = true
  db_name                       = "dense"
  db_subnet_group_name          = aws_db_subnet_group.this.name
  parameter_group_name          = aws_db_parameter_group.this.name
  vpc_security_group_ids        = [aws_security_group.data["postgres"].id]
  publicly_accessible           = false
  multi_az                      = true
  storage_type                  = "gp3"
  allocated_storage             = local.medium ? 200 : 100
  max_allocated_storage         = 1000
  storage_encrypted             = true
  kms_key_id                    = aws_kms_key.this.arn
  ca_cert_identifier            = "rds-ca-rsa2048-g1"
  backup_retention_period       = var.retention_days
  backup_window                 = "03:00-04:00"
  maintenance_window            = "sun:05:00-sun:06:00"
  deletion_protection           = true
  skip_final_snapshot           = false
  final_snapshot_identifier     = "${var.prefix}-final"
  delete_automated_backups      = false
  copy_tags_to_snapshot         = true
  lifecycle { prevent_destroy = true }
}

# Only metadata is durable. Operator-created secrets use the default AWS key.
data "aws_secretsmanager_secret" "runtime" {
  for_each = local.keys
  name     = "${var.prefix}/${each.key}"
}

ephemeral "aws_secretsmanager_secret_version" "redis" {
  secret_id  = data.aws_secretsmanager_secret.runtime["redis-password"].arn
  version_id = var.redis.version_id
}

resource "aws_iam_role_policy" "reader" {
  name = "runtime-only"
  role = aws_iam_role.irsa["reader"].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["secretsmanager:GetSecretValue", "secretsmanager:DescribeSecret"]
      Resource = [for secret in data.aws_secretsmanager_secret.runtime : secret.arn]
    }]
  })
}

resource "aws_elasticache_subnet_group" "this" {
  name       = var.prefix
  subnet_ids = local.private_ids
}

resource "aws_elasticache_replication_group" "this" {
  replication_group_id       = var.prefix
  description                = "Dense-Mem coordination"
  engine                     = "redis"
  engine_version             = "7.1"
  parameter_group_name       = "default.redis7"
  node_type                  = local.medium ? "cache.m6g.xlarge" : "cache.m6g.large"
  num_cache_clusters         = 2
  automatic_failover_enabled = true
  multi_az_enabled           = true
  subnet_group_name          = aws_elasticache_subnet_group.this.name
  security_group_ids         = [aws_security_group.data["redis"].id]
  port                       = 6379
  at_rest_encryption_enabled = true
  transit_encryption_enabled = true
  transit_encryption_mode    = "required"
  auth_token_wo              = ephemeral.aws_secretsmanager_secret_version.redis.secret_string
  auth_token_wo_version      = var.redis.revision
  auth_token_update_strategy = var.redis.strategy
  apply_immediately          = true
  maintenance_window         = "sun:06:00-sun:07:00"
  lifecycle { prevent_destroy = true }
}

output "operations" {
  value = {
    cluster        = aws_eks_cluster.this.name
    private_subnets = local.private_ids
    operator_sg    = aws_security_group.operator.id
    vpc            = aws_vpc.this.id
    lb_role        = aws_iam_role.irsa["lb"].arn
    primary        = aws_db_instance.primary.address
    redis          = aws_elasticache_replication_group.this.primary_endpoint_address
    strict         = var.strict
    secret_ids     = { for k, s in data.aws_secretsmanager_secret.runtime : k => s.arn }
  }
}

output "binding" {
  value = {
    reader_annotations = { "eks.amazonaws.com/role-arn" = aws_iam_role.irsa["reader"].arn }
    store_json = jsonencode({ aws = {
      service = "SecretsManager"
      region  = var.region
      auth    = { jwt = { serviceAccountRef = { name = "runtime-reader" } } }
    } })
    keys       = { for k, s in data.aws_secretsmanager_secret.runtime : k => s.arn }
    redis_host = aws_elasticache_replication_group.this.primary_endpoint_address
    redis_port = 6379
    redis_ca   = ""
    lb_annotations = {
      "service.beta.kubernetes.io/aws-load-balancer-type"            = "external"
      "service.beta.kubernetes.io/aws-load-balancer-scheme"          = "internet-facing"
      "service.beta.kubernetes.io/aws-load-balancer-nlb-target-type" = "instance"
      "service.beta.kubernetes.io/aws-load-balancer-attributes"      = "load_balancing.cross_zone.enabled=true"
      "service.beta.kubernetes.io/aws-load-balancer-healthcheck-protocol" = "http"
      "service.beta.kubernetes.io/aws-load-balancer-healthcheck-path"     = "/healthz"
    }
  }
}
