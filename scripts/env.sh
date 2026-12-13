#!/usr/bin/env bash
# Shared settings. Keep CLUSTER_NAME / REGION in sync with cluster/cluster.yaml.
export CLUSTER_NAME="eks-demo"
export REGION="ap-south-1"
export NAMESPACE="demo"
export APP="orders-api"
export ECR_REPO="eks-demo/orders-api"
export ACCOUNT_ID="$(aws sts get-caller-identity --query Account --output text)"
export ECR_REGISTRY="${ACCOUNT_ID}.dkr.ecr.${REGION}.amazonaws.com"
export ECR_URI="${ECR_REGISTRY}/${ECR_REPO}"
