#!/usr/bin/env bash
# Demo 3: rolling update v1 -> v2, a BAD release that gets stuck, and rollback with kubectl.
# Prereq: ./scripts/02-build-push.sh v2
set -uo pipefail
source "$(dirname "$0")/env.sh"
NS="$NAMESPACE"; D="deploy/$APP"
ALB=$(kubectl -n $NS get ingress $APP -o jsonpath='{.status.loadBalancer.ingress[0].hostname}')

echo ">> Background curl loop so you can SEE versions switch with zero errors"
( while true; do curl -s -m 2 "http://$ALB/api/info" | grep -o '"version":"[^"]*"' || echo "REQUEST FAILED"; sleep 0.5; done ) > rollout-traffic.log 2>&1 &
CURL=$!

echo; echo "== Step 1: rolling update v1 -> v2 =="
kubectl -n $NS set image $D $APP="$ECR_URI:v2"
kubectl -n $NS annotate $D kubernetes.io/change-cause="update to v2" --overwrite
kubectl -n $NS rollout status $D --timeout=180s
kubectl -n $NS rollout history $D
kubectl -n $NS get rs

echo; echo "== Step 2: ship a BAD release (readiness always fails) =="
kubectl -n $NS set env $D BREAK_READINESS=true
kubectl -n $NS annotate $D kubernetes.io/change-cause="bad release: readiness broken" --overwrite
kubectl -n $NS rollout status $D --timeout=60s || echo "!! Rollout stuck as expected - maxUnavailable=0 keeps old v2 pods serving"
kubectl -n $NS get pods

echo; echo "== Step 3: rollback =="
kubectl -n $NS rollout undo $D
kubectl -n $NS rollout status $D --timeout=120s
kubectl -n $NS rollout history $D

echo; echo "== (Optional) roll all the way back to revision 1 (v1): kubectl -n $NS rollout undo $D --to-revision=1"

sleep 3; kill $CURL 2>/dev/null
echo; echo "Traffic during the whole demo (counts per response):"
sort rollout-traffic.log | uniq -c
