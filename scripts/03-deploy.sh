#!/usr/bin/env bash
# Deploy all manifests with the given image tag.  Usage: ./scripts/03-deploy.sh v1
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/env.sh
TAG="${1:-v1}"

kubectl apply -f k8s/00-namespace.yaml
# RBAC first: the Deployment references the orders-api service account, and pods
# are rejected until it exists.
kubectl apply -f k8s/06-rbac.yaml
sed "s#__IMAGE__#${ECR_URI}:${TAG}#" k8s/01-deployment.yaml | kubectl apply -f -
kubectl apply -f k8s/02-service.yaml -f k8s/03-ingress.yaml -f k8s/04-hpa.yaml -f k8s/05-pdb.yaml
kubectl -n "$NAMESPACE" annotate deploy/"$APP" kubernetes.io/change-cause="initial deploy $TAG" --overwrite

kubectl -n "$NAMESPACE" rollout status deploy/"$APP" --timeout=180s
kubectl -n "$NAMESPACE" get deploy,rs,pods,svc,ingress,hpa -o wide

echo ">> Waiting for ALB address (2-3 min the first time)..."
for i in $(seq 1 40); do
  ALB=$(kubectl -n "$NAMESPACE" get ingress "$APP" -o jsonpath='{.status.loadBalancer.ingress[0].hostname}' 2>/dev/null || true)
  [ -n "$ALB" ] && break; sleep 10
done
echo "App URL: http://$ALB/   (DNS can take another 1-2 min to resolve)"
echo "Try:  curl http://$ALB/"
