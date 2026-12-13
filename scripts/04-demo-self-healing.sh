#!/usr/bin/env bash
# Demo 1: self-healing, which Kubernetes does at two different layers.
#
#   (a) delete a pod      -> the ReplicaSet notices desired != actual and creates
#                            a REPLACEMENT pod (new name, new IP)
#   (b) break liveness    -> the kubelet restarts the CONTAINER in place after
#                            failureThreshold consecutive failures (same pod
#                            name and IP, RESTARTS goes up)
#
# Saves evidence to self-healing-evidence.log
set -uo pipefail
cd "$(dirname "$0")/.."
source scripts/env.sh
NS="$NAMESPACE"; LOG="self-healing-evidence.log"; : > "$LOG"

{
  echo "Self-healing evidence - $(date)"
  echo "cluster=$CLUSTER_NAME region=$REGION namespace=$NS app=$APP"
  echo
  echo "== Pods before =="
} | tee -a "$LOG"
kubectl -n $NS get pods -o wide | tee -a "$LOG"

POD=$(kubectl -n $NS get pods -l app=$APP -o jsonpath='{.items[0].metadata.name}')

{
  echo
  echo "== (a) Deleting pod $POD - the ReplicaSet should create a replacement =="
} | tee -a "$LOG"
kubectl -n $NS delete pod "$POD" --wait=false | tee -a "$LOG"
sleep 10
kubectl -n $NS get pods -o wide | tee -a "$LOG"
echo ">> the deleted pod is gone and a new name has appeared - that is the ReplicaSet reconciling" | tee -a "$LOG"

# Pick a pod that is actually Ready; a replacement may still be starting.
POD=$(kubectl -n $NS get pods -l app=$APP \
  -o jsonpath='{range .items[?(@.status.phase=="Running")]}{.metadata.name}{"\n"}{end}' | head -1)

{
  echo
  echo "== (b) Breaking liveness inside $POD - kubelet restarts the container =="
} | tee -a "$LOG"

# Port-forward straight to the pod so we hit this exact one, not a random pod
# behind the Service.
kubectl -n $NS port-forward "pod/$POD" 18080:8080 >/dev/null 2>&1 &
PF=$!
sleep 4
curl -s -m 5 localhost:18080/crash | tee -a "$LOG"
kill $PF 2>/dev/null; wait $PF 2>/dev/null

echo ">> watching ~60s - RESTARTS should go 0 -> 1 and READY dip to 0/1" | tee -a "$LOG"
for _ in $(seq 1 12); do
  sleep 5
  kubectl -n $NS get pod "$POD" --no-headers 2>/dev/null | tee -a "$LOG"
done

{
  echo
  echo "== kubelet events proving the restart =="
} | tee -a "$LOG"
kubectl -n $NS describe pod "$POD" 2>/dev/null \
  | grep -E "Liveness probe failed|failed liveness probe|Started container|Killing" | tail -6 | tee -a "$LOG"

echo | tee -a "$LOG"
echo "Evidence saved to $LOG" | tee -a "$LOG"
