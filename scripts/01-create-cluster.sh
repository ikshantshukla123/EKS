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

echo ">> 3/5 Installing metrics-server (required by HPA)"
kubectl apply -f https://github.com/kubernetes-sigs/metrics-server/releases/latest/download/components.yaml
kubectl -n kube-system rollout status deploy/metrics-server --timeout=180s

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
eksctl create addon --cluster "$CLUSTER_NAME" --region "$REGION" \
  --name amazon-cloudwatch-observability --force || \
  echo "!! Add-on install failed - enable it from EKS console > Add-ons instead"

echo "Cluster ready."
kubectl get pods -A
