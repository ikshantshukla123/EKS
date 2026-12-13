#!/usr/bin/env bash
# Demo 1: self-healing.  (a) delete a pod -> ReplicaSet recreates it
#                        (b) break liveness -> kubelet restarts the container
set -euo pipefail
source "$(dirname "$0")/env.sh"
NS="$NAMESPACE"

echo "== Pods before =="; kubectl -n $NS get pods -o wide
POD=$(kubectl -n $NS get pods -l app=$APP -o jsonpath='{.items[0].metadata.name}')

echo; echo "== (a) Deleting pod $POD - Deployment controller should replace it =="
kubectl -n $NS delete pod "$POD" --wait=false
sleep 8; kubectl -n $NS get pods -o wide

POD=$(kubectl -n $NS get pods -l app=$APP -o jsonpath='{.items[0].metadata.name}')
echo; echo "== (b) Calling /crash inside $POD - liveness probe will fail 3x then restart =="
kubectl -n $NS port-forward "pod/$POD" 18080:8080 >/dev/null 2>&1 & PF=$!
sleep 3; curl -s localhost:18080/crash; kill $PF || true
echo "Watching for ~45s (RESTARTS column should go 0 -> 1)..."
for i in 1 2 3 4 5 6 7 8 9; do sleep 5; kubectl -n $NS get pod "$POD" --no-headers; done
echo; kubectl -n $NS describe pod "$POD" | grep -A2 -i "liveness probe failed" | head -5 || true
