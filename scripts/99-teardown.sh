#!/usr/bin/env bash
# Deletes EVERYTHING so you are not billed. Run right after the demo.
set -uo pipefail
cd "$(dirname "$0")/.."
source scripts/env.sh

echo ">> Deleting app namespace first (lets the controller remove the ALB + target groups)"
kubectl delete namespace "$NAMESPACE" --wait=true --timeout=300s
sleep 30

echo ">> Removing the ALB controller"
helm uninstall aws-load-balancer-controller -n kube-system || true

echo ">> Deleting the cluster, node group, VPC, NAT gateway (CloudFormation stacks) - ~15 min"
eksctl delete cluster -f cluster/cluster.yaml --wait --disable-nodegroup-eviction

echo ">> Deleting ECR repository and images"
aws ecr delete-repository --repository-name "$ECR_REPO" --region "$REGION" --force || true

echo ">> Deleting leftover CloudWatch log groups"
for lg in $(aws logs describe-log-groups --region "$REGION" \
    --log-group-name-prefix "/aws/containerinsights/$CLUSTER_NAME" --query 'logGroups[].logGroupName' --output text); do
  aws logs delete-log-group --log-group-name "$lg" --region "$REGION"
done
aws logs delete-log-group --log-group-name "/aws/eks/$CLUSTER_NAME/cluster" --region "$REGION" 2>/dev/null || true

echo "Done. Double-check in the console: EC2 > Load Balancers, VPC > NAT gateways, Elastic IPs should be empty."
