#!/usr/bin/env bash
# Build the image and push it to ECR.  Usage: ./scripts/02-build-push.sh v1
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/env.sh
TAG="${1:-v1}"

echo ">> Ensuring ECR repo exists (scan on push, immutable tags, KMS encryption)"
aws ecr describe-repositories --repository-names "$ECR_REPO" --region "$REGION" >/dev/null 2>&1 || \
aws ecr create-repository --repository-name "$ECR_REPO" --region "$REGION" \
  --image-scanning-configuration scanOnPush=true \
  --image-tag-mutability IMMUTABLE \
  --encryption-configuration encryptionType=KMS >/dev/null

if aws ecr describe-images --repository-name "$ECR_REPO" --image-ids imageTag="$TAG" --region "$REGION" >/dev/null 2>&1; then
  echo ">> $ECR_URI:$TAG already exists (tags are immutable) - skipping build"; exit 0
fi

echo ">> Logging Docker into ECR"
aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$ECR_REGISTRY"

# --platform linux/amd64 matters if you are on an Apple Silicon Mac: t3 nodes are x86.
echo ">> Building and pushing $ECR_URI:$TAG"
docker buildx build --platform linux/amd64 \
  --build-arg APP_VERSION="$TAG" \
  -t "$ECR_URI:$TAG" --push app/

echo ">> Image scan findings (may take ~30s to appear):"
sleep 20
aws ecr describe-image-scan-findings --repository-name "$ECR_REPO" --image-id imageTag="$TAG" \
  --region "$REGION" --query 'imageScanFindings.findingSeverityCounts' --output table || true
