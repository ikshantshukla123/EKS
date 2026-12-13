#!/usr/bin/env bash
# Cluster setup script: EKS + managed node group + add-ons. Takes ~20 minutes.
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/env.sh

echo ">> 1/5 Creating EKS cluster '$CLUSTER_NAME' in $REGION (VPC, subnets in multiple AZs, managed node group)"
eksctl create cluster -f cluster/cluster.yaml

echo ">> 2/5 Updating kubeconfig"
aws eks update-kubeconfig --name "$CLUSTER_NAME" --region "$REGION"
kubectl get nodes -o wide

echo ">> 3/5 Ensuring metrics-server is present (required by HPA)"
# EKS 1.33+ ships metrics-server as a managed add-on, and on those clusters it is
# already installed. Applying the upstream components.yaml on top of it fails
# ("spec.selector: field is immutable") AND overwrites the v1beta1.metrics.k8s.io
# APIService, which takes the metrics API down - so use the add-on, not the
# upstream manifest. --resolve-conflicts OVERWRITE repairs a cluster where the
# upstream manifest was already applied.
if aws eks describe-addon --cluster-name "$CLUSTER_NAME" --addon-name metrics-server --region "$REGION" >/dev/null 2>&1; then
  echo "   metrics-server add-on present; reconciling it"
  aws eks update-addon --cluster-name "$CLUSTER_NAME" --addon-name metrics-server \
    --region "$REGION" --resolve-conflicts OVERWRITE >/dev/null
else
  echo "   installing the metrics-server add-on"
  aws eks create-addon --cluster-name "$CLUSTER_NAME" --addon-name metrics-server \
    --region "$REGION" >/dev/null
fi

echo "   waiting for the metrics API to serve"
for _ in $(seq 1 30); do
  [ "$(kubectl get apiservice v1beta1.metrics.k8s.io \
       -o jsonpath='{.status.conditions[?(@.type=="Available")].status}' 2>/dev/null)" = "True" ] && break
  sleep 10
done
kubectl top nodes || echo "!! metrics API not ready yet - HPA will show <unknown> until it is"

echo ">> 4/5 Installing AWS Load Balancer Controller (turns Ingress into an ALB)"
VPC_ID=$(aws eks describe-cluster --name "$CLUSTER_NAME" --region "$REGION" \
  --query 'cluster.resourcesVpcConfig.vpcId' --output text)
helm repo add eks https://aws.github.io/eks-charts >/dev/null 2>&1 || true
helm repo update >/dev/null
helm upgrade --install aws-load-balancer-controller eks/aws-load-balancer-controller \
  -n kube-system \
  --set clusterName="$CLUSTER_NAME" \
  --set serviceAccount.create=false \
  --set serviceAccount.name=aws-load-balancer-controller \
  --set region="$REGION" \
  --set vpcId="$VPC_ID"
kubectl -n kube-system rollout status deploy/aws-load-balancer-controller --timeout=180s

echo ">> 5/5 Enabling CloudWatch Container Insights (amazon-cloudwatch-observability add-on)"
# applicationSignals is disabled on purpose. When it is on, the add-on's
# mutating webhook injects an opentelemetry-auto-instrumentation init container
# into every new pod, and that injected container sets neither
# allowPrivilegeEscalation=false nor capabilities.drop=[ALL]. In a namespace
# running Pod Security Admission "restricted" - which k8s/00-namespace.yaml does
# - the API server then refuses to create ANY new pod:
#
#   Error creating: pods "..." is forbidden: violates PodSecurity
#   "restricted:latest": allowPrivilegeEscalation != false (container
#   "opentelemetry-auto-instrumentation-java" must set ...)
#
# Existing pods keep running, so the cluster looks healthy until the next
# rollout or scale-up silently fails. Container Insights metrics and container
# logs are unaffected by this setting - they come from the cloudwatch-agent
# DaemonSet, not from auto-instrumentation.
eksctl create addon --cluster "$CLUSTER_NAME" --region "$REGION" \
  --name amazon-cloudwatch-observability --force || \
  echo "!! Add-on install failed - enable it from EKS console > Add-ons instead"

aws eks update-addon --cluster-name "$CLUSTER_NAME" --region "$REGION" \
  --addon-name amazon-cloudwatch-observability \
  --configuration-values '{"applicationSignals":{"enabled":false}}' \
  --resolve-conflicts OVERWRITE >/dev/null 2>&1 || true

echo "Cluster ready."
kubectl get pods -A
