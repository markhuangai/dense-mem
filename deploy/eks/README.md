# EKS reference

Start from [example](example/main.tf) and the [common procedure](../README.md). Use a dedicated commercial AWS account and a region with three standard AZs. Budget three NAT gateways, EIPs, NLB, cross-zone transfer, node ENIs, KMS, managed control plane, Multi-AZ RDS and Redis. Check the supported PostgreSQL 18 and Redis 7.1 instance classes, storage and restore quotas before provisioning.

## Before applying

Use short-lived AWS roles. Keep control and node grants separate from the two IRSA roles. The operator role gets cluster administration through an access entry. Precreate Secrets Manager entries in this region named `<prefix>/postgres-dsn`, `<prefix>/control-token`, `<prefix>/embedding-key`, `<prefix>/redis-password` and optionally `<prefix>/token`. Use same-account `aws/secretsmanager` encryption. Only Redis needs a value before apply. Store a random 16–128 character AUTH string with letters, digits and only `!&#$^<>-` as punctuation. Pass its **version ID**. Never use the token as a variable. Restrict the provisioner's GetSecretValue to this one secret. No runtime role may read the RDS-managed master secret.

Fetch the [upstream v3.8.0 IAM policy](https://github.com/kubernetes-sigs/aws-load-balancer-controller/blob/v3.8.0/docs/install/iam_policy.json) from raw GitHub into a private file. Its SHA-256 is pinned in [inputs.tf](inputs.tf). Inspect its account-wide discovery and tag-scoped mutation privileges. Bind it only to the controller.

```sh
curl -fsSL https://raw.githubusercontent.com/kubernetes-sigs/aws-load-balancer-controller/v3.8.0/docs/install/iam_policy.json \
  -o "$PRIVATE/lb-policy.json"
```

Add inputs to the [site block](../README.md#provisioning-boundary). Replace every example ID and release. Choose an AL2023 build for the selected minor and compatible pinned add-on versions from EKS. Require the VPC CNI build to support `enableNetworkPolicy` and `NETWORK_POLICY_ENFORCING_MODE`. Start with `strict = false`.

```hcl
prefix         = "dm-unique02"
region         = "us-east-2"
admin_role_arn = "arn:aws:iam::123456789012:role/private-operator"
lb_policy_file = "/secure/lb-policy.json"
strict         = false
versions = {
  kubernetes = "1.35"
  node       = "1.35.5-20260615"
  cni        = "v1.21.1-eksbuild.1"
  proxy      = "v1.35.5-eksbuild.1"
  dns        = "v1.13.2-eksbuild.1"
}
redis = {
  version_id = "00000000-0000-0000-0000-000000000000"
  revision   = 1
  strategy   = "SET"
}
```

Run the common provisioning stage. Allow the private runner to resolve the public OIDC discovery endpoint and the private cluster name. Attach `operations.operator_sg` to the approved runner ENI in a private subnet alongside tightly controlled egress for API HTTPS, PostgreSQL 5432 and Redis 6379. Use the managed RDS master only for [bootstrap](../README.md#database-bootstrap) in `dense`. Verify the regional RDS CA bundle, save it as `$PRIVATE/postgres-ca.pem` and use the primary DNS endpoint with `sslmode=verify-full`. Populate all remaining runtime secrets. Keep the Redis replication group nonclustered and use its TLS primary, never a reader endpoint.

## Before installing the gateway

Set `REGION` and `PREFIX` to match the selected account. Use the approved role to obtain private kubeconfig. Follow the [common namespace and policy step](../README.md#private-controller-stage), then run the following before installing Traefik. Confirm the controller ServiceAccount is the exact IRSA subject.

```sh
ops="$PRIVATE/operations.local.json"
kubectl apply -f ../bootstrap.yaml
helm repo add eks https://aws.github.io/eks-charts
helm install aws-load-balancer-controller eks/aws-load-balancer-controller -n kube-system \
  --version 3.8.0 -f ../controller.yaml --set-string clusterName="$PREFIX",region="$REGION" \
  --set-string vpcId="$(jq -er .vpc "$ops")" \
  --set-string "serviceAccount.annotations.eks\.amazonaws\.com/role-arn=$(jq -er .lb_role "$ops")" \
  --wait --timeout 10m
```

Continue with the common certificate, secret and gateway controllers in **standard** mode. No application pods or untrusted tenants yet. Ensure CoreDNS, kube-proxy, API, controller leader election, STS, Secrets Manager, admission callbacks, gateway, solver and application ingress and egress are covered. Match Service and container ports (including the 443 webhook overlays). Preserve the existing managed-system egress policy only in the dedicated cluster. Add explicit policies first for extra agents, non-443 provider endpoints, OTLP, Prometheus or monitoring namespaces.

After staging the chart and values in the [certificate and server stage](../README.md#certificate-and-server-stage), **pause before helm install dense**. Stage the chart's ingress policy with Helm ownership so the release can adopt it.

```sh
helm template dense "$chart" -n dense -f "$values" --show-only templates/policy.yaml |
  kubectl create --dry-run=client -n dense -f - -o json |
  jq -e 'select(.kind == "NetworkPolicy" and .metadata.name == "dense")
    | .metadata.labels["app.kubernetes.io/managed-by"]="Helm"
    | .metadata.annotations["meta.helm.sh/release-name"]="dense"
    | .metadata.annotations["meta.helm.sh/release-namespace"]="dense"' |
  kubectl apply -n dense -f -
```

Persist `strict = true` in the same inputs and review a new infrastructure plan limited to the CNI transition. Apply and refresh outputs. Wait for all aws-node agents and policy endpoints, recheck DNS, webhook, gateway and controller health, then prove a newly starting workload is isolated immediately. Do not launch the server if strict enforcement or an essential dependency fails. Keep this order during upgrades. Use the common installation procedure with the same values. The instance-target NLB uses Local health checks, cross-zone balancing and client IP preservation. Check the healthCheckNodePort and local targets in each AZ. The default 350-second TCP idle limit is configurable. Size it above the longest expected silent interval and verify stream heartbeats.

## Rotation and recovery

1. Publish the next secret version as AWSPENDING without moving AWSCURRENT. Set its exact `version_id`, increment `revision` and set `strategy = "ROTATE"`. Review the diff for unrelated changes because Redis changes apply immediately.
2. Wait for availability and authenticate **fresh** TLS connections using both versions. Only then move AWSCURRENT to the pending version. Check External Secrets refresh time, renew pods sequentially and confirm fresh connections with the new token.
3. Set `strategy = "SET"` with the **same new version ID** and another revision increment. Apply immediately. Confirm new success and old rejection on new connections. If sync fails, keep both valid and resolve the cause before retirement.

Restore RDS snapshot or PITR into a separate private Multi-AZ target with equivalent KMS permissions, CA, parameter and security groups. Recheck grants and isolated data before switching the DSN. Retain KMS keys for the full snapshot lifetime. Verify a unique final snapshot identifier before separately authorized retirement. Remove NLB Services while the controller and its role remain available. Confirm residual volumes, ENIs, snapshots, runtime secrets, addresses, gateway charges and keys.
