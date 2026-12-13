#!/usr/bin/env bash
# Demo 3: a rolling update, a BAD release that gets stuck, and rollback.
#
# Usage:  ./scripts/06-demo-rollout.sh [target-tag]     (default: v4)
# Prereq: that tag must already be in ECR - ./scripts/02-build-push.sh v4
set -uo pipefail
source "$(dirname "$0")/env.sh"
NS="$NAMESPACE"; D="deploy/$APP"
TARGET="${1:-v4}"
FROM=$(kubectl -n "$NS" get deploy "$APP" -o jsonpath='{.spec.template.spec.containers[0].image}' | sed 's/.*://')
echo "Rolling $FROM -> $TARGET"
ALB=$(kubectl -n $NS get ingress $APP -o jsonpath='{.status.loadBalancer.ingress[0].hostname}')

echo ">> Background curl loop so you can SEE versions switch with zero errors"
( while true; do curl -s -m 2 "http://$ALB/api/info" | grep -o '"version":"[^"]*"' || echo "REQUEST FAILED"; sleep 0.5; done ) > rollout-traffic.log 2>&1 &
CURL=$!

echo; echo "== Step 1: rolling update $FROM -> $TARGET =="
kubectl -n $NS set image $D $APP="$ECR_URI:$TARGET"
kubectl -n $NS annotate $D kubernetes.io/change-cause="update to $TARGET" --overwrite
kubectl -n $NS rollout status $D --timeout=180s
kubectl -n $NS rollout history $D
kubectl -n $NS get rs

echo; echo "== Step 2: ship a BAD release (readiness always fails) =="
kubectl -n $NS set env $D BREAK_READINESS=true
kubectl -n $NS annotate $D kubernetes.io/change-cause="bad release: readiness broken" --overwrite
kubectl -n $NS rollout status $D --timeout=60s || echo "!! Rollout stuck as expected - maxUnavailable=0 keeps the old $TARGET pods serving"
kubectl -n $NS get pods

echo; echo "== Step 3: rollback =="
kubectl -n $NS rollout undo $D
kubectl -n $NS rollout status $D --timeout=120s
kubectl -n $NS rollout history $D

echo; echo "== (Optional) roll all the way back to revision 1 (v1): kubectl -n $NS rollout undo $D --to-revision=1"

sleep 3; kill $CURL 2>/dev/null
echo; echo "Traffic during the whole demo (counts per response):"
sort rollout-traffic.log | uniq -c
