# Viva cheat sheet: EKS microservice

## 2-minute pitch (say this first)
"I deployed a Go microservice on EKS. The cluster is created by eksctl from one config file, which becomes CloudFormation. It uses a managed node group of two t3.medium nodes in private subnets across two AZs. The image is built with a multi-stage Dockerfile into a distroless non-root image and pushed to ECR with scan-on-push. The Deployment has readiness and liveness probes, so a broken pod is restarted and never receives traffic. An HPA scales from 2 to 8 pods at 50% CPU. An ALB Ingress, created by the AWS Load Balancer Controller through an IRSA role, exposes the service. The app also serves a live board that reads the Kubernetes API through a read-only service account, so you can watch the cluster react instead of reading kubectl output. I'll show self-healing, HPA scaling under load, a rolling update from v1 to v2, a bad release getting stuck, and a rollback with `kubectl rollout undo`. Container Insights handles monitoring, and a teardown script deletes everything."

## Demo order (≈10 min)
Open the ALB URL on the big screen and keep a terminal beside it: the board shows the effect, kubectl proves it.

1. **The board** — point out the replica strip, the two AZs in the Nodes panel, and the pod serving you (marked in the Pods table). Refresh a few times: a different pod answers → load balancing.
2. `kubectl get nodes -L topology.kubernetes.io/zone` (2 nodes, 2 AZs — matches the board)
3. **Self-healing** — click *Break a pod's health check*. The log line appears, then ~30s later that pod's restart count goes 0 → 1 and the block flashes red. Confirm with `kubectl -n demo get pods` and `kubectl -n demo describe pod <pod>` (shows `Liveness probe failed`). Then `kubectl -n demo delete pod <pod>` to show the ReplicaSet replacing it too.
4. **Autoscaling** — click *Drive CPU load*. CPU climbs past the 50% target, then blocks fill the empty slots up to 8. Confirm with `kubectl -n demo get hpa -w`. Click *Stop load* and mention the 60s stabilisation window before scale-in.
5. **Rolling update + rollback** — `./scripts/06-demo-rollout.sh`, with the board visible: revision increments, version flips to v2, then the bad release sticks with red (unready) blocks that never take traffic, then `rollout undo` recovers. The traffic log at the end shows zero failed requests.
6. CloudWatch Container Insights dashboard
7. Mention teardown and cost

If anything misbehaves, the scripted path still works: `04-demo-self-healing.sh`, `05-demo-hpa.sh` (writes `hpa-evidence.log`), `06-demo-rollout.sh`.

## Likely questions

**EKS vs ECS?** EKS is managed Kubernetes: portable, with a huge ecosystem (Helm, HPA, operators), but more complex and it charges $0.10/hr for the control plane. ECS is AWS-native, simpler, and has no control-plane fee.

**What does AWS manage in EKS?** The control plane (API server, etcd, scheduler) runs across 3 AZs and AWS patches it. You manage the worker nodes, add-ons and workloads. With a managed node group, AWS provisions the EC2 Auto Scaling group and handles node upgrades and draining.

**Managed node group vs self-managed vs Fargate?** Managed: AWS handles the node lifecycle. Self-managed: you own the ASG and AMI. Fargate: serverless pods with no nodes, but no DaemonSets and no GPUs.

**Liveness vs readiness vs startup probe?** Readiness failing removes the pod from Service endpoints and ALB targets, with no restart. Liveness failing makes the kubelet restart the container. A startup probe delays the other two for slow-starting apps.

**How does self-healing actually work?** Controllers run a reconcile loop: the ReplicaSet keeps the desired replica count, so a deleted pod is recreated. The kubelet restarts a container whose liveness probe fails. The managed node group's ASG replaces an unhealthy EC2 node.

**How does HPA decide?** metrics-server collects CPU usage. HPA computes `desired = ceil(current × currentUtil / target)`, using utilization as a percentage of the **request**. That's why resource requests are mandatory. It re-evaluates every 15 seconds.

**HPA vs Cluster Autoscaler / Karpenter?** HPA adds pods. Cluster Autoscaler or Karpenter add nodes when pods are Pending for lack of capacity. In production you'd use both.

**Rolling update parameters?** `maxSurge: 1` allows 1 extra pod during the update. `maxUnavailable: 0` means capacity never drops. Combined with readiness probes this gives zero downtime, and a bad version stalls instead of taking traffic.

**How does rollback work?** Each change to the pod template creates a new ReplicaSet. The old ones are kept (`revisionHistoryLimit`). `rollout undo` scales the previous ReplicaSet back up. `--to-revision=N` picks a specific one.

**Rolling vs blue-green vs canary?** Rolling: gradual in place, cheap, but two versions run side by side. Blue-green: a full second environment, then a traffic switch; instant rollback but double cost. Canary: a small % of traffic goes to the new version first (Argo Rollouts, ALB weighted target groups).

**How does the dashboard know what the cluster is doing?** The pod has a Kubernetes service account, `orders-api`, bound to a read-only Role (pods, deployments, replicasets, HPAs, pod metrics) plus a ClusterRole for nodes. The kubelet mounts a short-lived token at `/var/run/secrets/kubernetes.io/serviceaccount/`, and the app calls the API server over HTTPS with it as a bearer token, trusting the mounted cluster CA. It polls once every 2 seconds.

**RBAC vs IRSA — aren't those the same thing?** No, they are two different authorisation layers. RBAC decides what an identity may do *inside* Kubernetes (read pods in the `demo` namespace). IRSA decides what a pod may do *in AWS* (the ALB controller creating load balancers). This project uses both: RBAC for the dashboard, IRSA for the AWS Load Balancer Controller.

**Why not use client-go?** It would pull in tens of megabytes of dependencies for five GET requests. Calling the REST API directly with the standard library keeps `go.mod` dependency-free and the final image a single static binary on distroless. For anything beyond reading — watches, informers, writes, caching — client-go is the right choice.

**Is it safe for an app to read the cluster API?** It is least-privilege and read-only: no writes, no secrets, nothing outside what the board renders. The real risk here is the demo endpoints (`/crash`, `/api/demo/*`, `/api/load/*`), which intentionally damage pods and sit behind an internet-facing ALB. They are gated by `DEMO_MODE`; in production you set it to `false`, or put the board behind authentication on an internal Ingress.

**How does the load test avoid oscillating?** If you drive load only through the ALB, the pods the HPA adds get little or no traffic, utilisation drops and the HPA scales back in. So the pod receiving the request becomes a coordinator: it lists its siblings via the API and pushes load to each pod IP directly, re-fanning-out every 5 seconds to enroll newly created pods. Each burn has its own deadline, so if the coordinator dies the load expires instead of running forever.

**Did anything break while you built it? How did you debug it?** Two things, both worth describing because the debugging is the interesting part.

*1. The HPA sat at `<unknown>` forever.* EKS 1.33+ ships metrics-server as a managed add-on, so it was already installed. My setup script also applied the upstream `components.yaml`, which failed on an immutable selector — and on its way through it overwrote the `v1beta1.metrics.k8s.io` APIService, taking the metrics API down. `kubectl top nodes` returned "Metrics API not available", and because the script ran under `set -e` it aborted there, so the ALB controller and Container Insights never installed either. Fixed by reconciling the add-on with `--resolve-conflicts OVERWRITE` and dropping the upstream manifest from the script. **Lesson: check whether the platform already provides a component before installing your own.**

*2. A rolling update silently refused to roll.* `kubectl rollout status` reported a progress-deadline timeout, which looks like slowness. But `kubectl get rs` showed the new ReplicaSet at `DESIRED 1 / CURRENT 0` — the pod was never created at all, so this was an admission failure, not a scheduling one. `kubectl describe rs` gave it away: the Container Insights add-on enables Application Signals, whose mutating webhook injects an `opentelemetry-auto-instrumentation-java` container that sets neither `allowPrivilegeEscalation=false` nor `capabilities.drop=[ALL]` — both required by the `restricted` Pod Security Admission policy on my namespace. Two features of my own design fighting each other. Fixed by disabling Application Signals on the add-on; Container Insights metrics and logs still work because those come from the cloudwatch-agent DaemonSet. **Lesson: `DESIRED` vs `CURRENT` on the ReplicaSet tells you whether the problem is admission or scheduling.**

**What is IRSA? Why use it?** IAM Roles for Service Accounts: the cluster's OIDC provider lets a specific Kubernetes service account assume an IAM role. That gives least privilege per pod, instead of granting the whole node role ALB permissions. (The newer option is EKS Pod Identity.)

**Why `target-type: ip`?** The ALB registers pod IPs directly (possible because the VPC CNI gives pods real VPC IPs). That saves the NodePort hop and gives more accurate health checks.

**Ingress vs Service type LoadBalancer?** LoadBalancer creates one NLB/CLB per service at L4. Ingress uses one ALB at L7 with path and host routing across many services.

**Why private subnets for nodes?** No public IPs means a smaller attack surface. Inbound traffic arrives only through the ALB, and outbound goes through the NAT gateway.

**Security measures?** Non-root distroless image, read-only root FS, all capabilities dropped, PSA restricted, IRSA, IMDSv2, ECR scanning and KMS encryption, encrypted EBS, private nodes, GitHub OIDC with no static keys. Kubernetes Secrets are envelope-encrypted with KMS. For app secrets I'd use Secrets Manager with the Secrets Store CSI driver.

**What's in the PodDisruptionBudget?** `minAvailable: 1`. During node drains (upgrades) Kubernetes won't evict below 1 pod.

**Why multi-stage Docker?** The build tools stay in the first stage. The final image is only the static binary on distroless (~10 MB), which means a smaller attack surface and faster pulls.

**What if an entire AZ fails?** The control plane survives (AWS runs it across 3 AZs). Pods are spread across AZs with topologySpreadConstraints, and the ALB stops routing to the dead AZ. Weak point: a single NAT gateway. Fix: `nat.gateway: HighlyAvailable`.

**How would you add HTTPS?** Get an ACM certificate, then add the annotations `alb.ingress.kubernetes.io/certificate-arn` and `listen-ports: [{"HTTP":80},{"HTTPS":443}]` plus `ssl-redirect: '443'`.

**What would you change for production?** Terraform with remote state (S3 + DynamoDB lock), Karpenter, HA NAT, HTTPS, GitOps (Argo CD), canary releases, private endpoint only, alarms routed to SNS/PagerDuty, network policies.

## Individual contribution (fill in honestly)
- I wrote: ...
- Teammate X wrote: ...
