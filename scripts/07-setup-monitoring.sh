#!/usr/bin/env bash
# Monitoring and alerting, as code.
#
# Container Insights gives metrics and dashboards, but metrics nobody looks at
# are not monitoring. This adds the alerting half: an SNS topic, an email
# subscription, three alarms that each map to a real failure mode, and a custom
# dashboard putting them on one screen.
#
# Idempotent - safe to re-run. Usage:
#   ./scripts/07-setup-monitoring.sh you@example.com
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/env.sh

EMAIL="${1:-}"
TOPIC_NAME="${CLUSTER_NAME}-alerts"

echo ">> 1/4 SNS topic for notifications"
TOPIC_ARN=$(aws sns create-topic --name "$TOPIC_NAME" --region "$REGION" --query TopicArn --output text)
echo "   $TOPIC_ARN"

if [ -n "$EMAIL" ]; then
  echo ">> 2/4 Subscribing $EMAIL (check your inbox and click Confirm)"
  aws sns subscribe --topic-arn "$TOPIC_ARN" --protocol email \
    --notification-endpoint "$EMAIL" --region "$REGION" --query SubscriptionArn --output text
else
  echo ">> 2/4 No email given, skipping subscription. Re-run with: $0 you@example.com"
fi

echo ">> 3/4 Alarms"

# Sustained high CPU. Two periods, not one, so a brief spike does not page
# anyone - the HPA is expected to absorb those on its own.
aws cloudwatch put-metric-alarm --region "$REGION" \
  --alarm-name "${CLUSTER_NAME}-${APP}-high-cpu" \
  --alarm-description "$APP pod CPU above 70% for 2 consecutive minutes - autoscaler should be reacting" \
  --namespace ContainerInsights --metric-name pod_cpu_utilization --statistic Average \
  --dimensions Name=ClusterName,Value="$CLUSTER_NAME" Name=Namespace,Value="$NAMESPACE" Name=Service,Value="$APP" \
  --period 60 --evaluation-periods 2 --threshold 70 \
  --comparison-operator GreaterThanThreshold --treat-missing-data notBreaching \
  --alarm-actions "$TOPIC_ARN" --ok-actions "$TOPIC_ARN"
echo "   ${CLUSTER_NAME}-${APP}-high-cpu"

# Container restarts. Self-healing working is good news, but it should be rare:
# a pod restarting repeatedly means the liveness probe is masking a real bug.
aws cloudwatch put-metric-alarm --region "$REGION" \
  --alarm-name "${CLUSTER_NAME}-${APP}-container-restarts" \
  --alarm-description "A container restarted - liveness probe failed and the kubelet healed it" \
  --namespace ContainerInsights --metric-name pod_number_of_container_restarts --statistic Maximum \
  --dimensions Name=ClusterName,Value="$CLUSTER_NAME" Name=Namespace,Value="$NAMESPACE" Name=Service,Value="$APP" \
  --period 60 --evaluation-periods 1 --threshold 0 \
  --comparison-operator GreaterThanThreshold --treat-missing-data notBreaching \
  --alarm-actions "$TOPIC_ARN"
echo "   ${CLUSTER_NAME}-${APP}-container-restarts"

# A node leaving the Ready state. The managed node group replaces it, but
# capacity is reduced until it does.
aws cloudwatch put-metric-alarm --region "$REGION" \
  --alarm-name "${CLUSTER_NAME}-failed-nodes" \
  --alarm-description "One or more worker nodes are not Ready" \
  --namespace ContainerInsights --metric-name cluster_failed_node_count --statistic Maximum \
  --dimensions Name=ClusterName,Value="$CLUSTER_NAME" \
  --period 60 --evaluation-periods 1 --threshold 0 \
  --comparison-operator GreaterThanThreshold --treat-missing-data notBreaching \
  --alarm-actions "$TOPIC_ARN"
echo "   ${CLUSTER_NAME}-failed-nodes"

echo ">> 4/4 Dashboard"
cat > /tmp/dashboard.json <<JSON
{
  "widgets": [
    { "type": "metric", "x": 0, "y": 0, "width": 12, "height": 6,
      "properties": {
        "title": "Running pods vs CPU utilisation",
        "region": "$REGION", "view": "timeSeries", "stacked": false,
        "metrics": [
          [ "ContainerInsights", "service_number_of_running_pods", "ClusterName", "$CLUSTER_NAME", "Namespace", "$NAMESPACE", "Service", "$APP", { "label": "running pods" } ],
          [ "ContainerInsights", "pod_cpu_utilization", "ClusterName", "$CLUSTER_NAME", "Namespace", "$NAMESPACE", "Service", "$APP", { "label": "pod CPU %", "yAxis": "right" } ]
        ],
        "annotations": { "horizontal": [ { "label": "HPA target 50%", "value": 50, "yAxis": "right" } ] }
      } },
    { "type": "metric", "x": 12, "y": 0, "width": 12, "height": 6,
      "properties": {
        "title": "Container restarts (self-healing)",
        "region": "$REGION", "view": "timeSeries",
        "metrics": [ [ "ContainerInsights", "pod_number_of_container_restarts", "ClusterName", "$CLUSTER_NAME", "Namespace", "$NAMESPACE", "Service", "$APP" ] ]
      } },
    { "type": "metric", "x": 0, "y": 6, "width": 12, "height": 6,
      "properties": {
        "title": "Node CPU and memory",
        "region": "$REGION", "view": "timeSeries",
        "metrics": [
          [ "ContainerInsights", "node_cpu_utilization", "ClusterName", "$CLUSTER_NAME" ],
          [ "ContainerInsights", "node_memory_utilization", "ClusterName", "$CLUSTER_NAME" ]
        ]
      } },
    { "type": "metric", "x": 12, "y": 6, "width": 12, "height": 6,
      "properties": {
        "title": "Cluster health",
        "region": "$REGION", "view": "timeSeries",
        "metrics": [
          [ "ContainerInsights", "cluster_node_count", "ClusterName", "$CLUSTER_NAME" ],
          [ "ContainerInsights", "cluster_failed_node_count", "ClusterName", "$CLUSTER_NAME" ]
        ]
      } }
  ]
}
JSON
aws cloudwatch put-dashboard --region "$REGION" \
  --dashboard-name "${CLUSTER_NAME}-overview" \
  --dashboard-body file:///tmp/dashboard.json >/dev/null
rm -f /tmp/dashboard.json
echo "   ${CLUSTER_NAME}-overview"

echo
echo "Done. Alarms sit in INSUFFICIENT_DATA until metrics arrive, then go OK."
echo "Dashboard: https://${REGION}.console.aws.amazon.com/cloudwatch/home?region=${REGION}#dashboards:name=${CLUSTER_NAME}-overview"
