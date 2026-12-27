resource "aws_kms_key" "this" {
  description             = "${var.prefix} cluster and storage"
  enable_key_rotation     = true
  deletion_window_in_days = 30
  lifecycle { prevent_destroy = true }
}

resource "aws_iam_role" "infrastructure" {
  for_each = { control = "eks.amazonaws.com", nodes = "ec2.amazonaws.com" }
  name     = "${var.prefix}-${each.key}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = each.value }
    }]
  })
}

resource "aws_iam_role_policy_attachment" "system" {
  for_each = {
    AmazonEKSClusterPolicy            = "control"
    AmazonEKSWorkerNodePolicy         = "nodes"
    AmazonEC2ContainerRegistryPullOnly = "nodes"
    AmazonEKS_CNI_Policy              = "nodes"
  }
  role       = aws_iam_role.infrastructure[each.value].name
  policy_arn = "arn:aws:iam::aws:policy/${each.key}"
}

resource "aws_eks_cluster" "this" {
  name                          = var.prefix
  version                       = var.versions.kubernetes
  role_arn                      = aws_iam_role.infrastructure["control"].arn
  deletion_protection           = true
  bootstrap_self_managed_addons = false
  access_config {
    authentication_mode                         = "API"
    bootstrap_cluster_creator_admin_permissions = false
  }
  vpc_config {
    endpoint_private_access = true
    endpoint_public_access  = false
    subnet_ids              = local.private_ids
  }
  encryption_config {
    provider { key_arn = aws_kms_key.this.arn }
    resources = ["secrets"]
  }
  depends_on = [aws_iam_role_policy_attachment.system, aws_route_table_association.private]
}

resource "aws_eks_access_entry" "operator" {
  cluster_name  = aws_eks_cluster.this.name
  principal_arn = var.admin_role_arn
}

resource "aws_eks_access_policy_association" "operator" {
  cluster_name  = aws_eks_cluster.this.name
  principal_arn = aws_eks_access_entry.operator.principal_arn
  policy_arn    = "arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy"
  access_scope { type = "cluster" }
}

resource "aws_eks_addon" "cni" {
  cluster_name  = aws_eks_cluster.this.name
  addon_name    = "vpc-cni"
  addon_version = var.versions.cni
  configuration_values = jsonencode({
    enableNetworkPolicy = "true"
    env                 = { NETWORK_POLICY_ENFORCING_MODE = var.strict ? "strict" : "standard" }
  })
}

resource "aws_eks_node_group" "this" {
  cluster_name    = aws_eks_cluster.this.name
  node_group_name = var.prefix
  node_role_arn   = aws_iam_role.infrastructure["nodes"].arn
  subnet_ids      = local.private_ids
  instance_types  = [local.medium ? "m6i.2xlarge" : "m6i.xlarge"]
  ami_type        = "AL2023_x86_64_STANDARD"
  version         = var.versions.kubernetes
  release_version = var.versions.node
  scaling_config {
    min_size     = 3
    max_size     = 9
    desired_size = local.medium ? 6 : 3
  }
  update_config { max_unavailable = 1 }
  depends_on = [aws_eks_addon.cni]
}

resource "aws_eks_addon" "system" {
  for_each      = { kube-proxy = var.versions.proxy, coredns = var.versions.dns }
  cluster_name  = aws_eks_cluster.this.name
  addon_name    = each.key
  addon_version = each.value
  depends_on    = [aws_eks_node_group.this]
}

locals {
  issuer = aws_eks_cluster.this.identity[0].oidc[0].issuer
}

resource "aws_iam_openid_connect_provider" "this" {
  url            = local.issuer
  client_id_list = ["sts.amazonaws.com"]
}

resource "aws_iam_role" "irsa" {
  for_each = { reader = "dense:runtime-reader", lb = "kube-system:aws-load-balancer-controller" }
  name     = "${var.prefix}-${each.key}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Federated = aws_iam_openid_connect_provider.this.arn }
      Action    = "sts:AssumeRoleWithWebIdentity"
      Condition = { StringEquals = {
        "${trimprefix(local.issuer, "https://")}:sub" = "system:serviceaccount:${each.value}"
        "${trimprefix(local.issuer, "https://")}:aud" = "sts.amazonaws.com"
      } }
    }]
  })
}

resource "aws_iam_role_policy" "lb" {
  name   = "load-balancers"
  role   = aws_iam_role.irsa["lb"].id
  policy = file(var.lb_policy_file)
}
