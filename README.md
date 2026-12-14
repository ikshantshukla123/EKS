# Microservice Deployment on Amazon EKS

This project deploys a containerized Go microservice (`orders-api`) on **Amazon EKS** with a **managed node group**. It covers **self-healing** (probes plus the ReplicaSet), **autoscaling** (HPA) and **zero-downtime rolling updates with rollback**. It is exposed through an **ALB Ingress** and monitored with **CloudWatch Container Insights**.

The service also serves a **live cluster board** at `/`, so the behaviour being demonstrated can be watched happening instead of being read out of `kubectl` output. See [the dashboard](#3-the-dashboard).

**Services used:** EKS, ECR, EC2 (managed node group), VPC, IAM (IRSA), Elastic Load Balancing (ALB), CloudWatch Container Insights
**Tools used:** kubectl, eksctl, Docker, Helm, Git, GitHub Actions

Who built what, why each service was picked over its alternative, and what broke along the way: [PROOF_OF_WORK.md](PROOF_OF_WORK.md).

---

## 1. Problem statement (What we are solving)
The platform team wants to evaluate Kubernetes on AWS. The requirement is to run a containerized service that:
- restarts or replaces unhealthy pods automatically (self-healing),
- scales out under load and back in when idle (HPA),
- ships new versions with no downtime and can be rolled back with one command,
- is reproducible from code (not set up by clicking in the console) and can be torn down cleanly.

| # | Requirement | How it is met | Evidence |
|---|---|---|---|
| R1 | Self-healing | Liveness probe → kubelet restarts the container; ReplicaSet replaces a deleted pod; managed node group replaces a failed node | `docs/self-healing-evidence.log` |
| R2 | Scales with load | HPA on CPU, 2–8 replicas at a 50% target of the CPU request | `docs/hpa-evidence.log` |
| R3 | No-downtime releases with rollback | RollingUpdate with `maxSurge 1 / maxUnavailable 0` plus readiness gating; `kubectl rollout undo` | `docs/rollout-demo.log`, `docs/rollout-traffic-sample.log` |
| R4 | Reproducible from code, torn down cleanly | eksctl ClusterConfig → CloudFormation, manifests in `k8s/`, scripts `00`–`08`, CI pipeline; `99-teardown.sh` deletes everything | `cluster/cluster.yaml`, `.github/workflows/deploy.yml` |

## 2. Architecture

```mermaid
flowchart LR
  U["User / browser / curl"] -->|"HTTP :80"| IGW

  subgraph VPC["VPC 10.20.0.0/16 — region ap-south-1"]
    subgraph PUB["Public subnets (one per AZ) — 10.20.0.0/19 · .32.0/19 · .64.0/19"]
      IGW["Internet Gateway"] --> ALB["Application Load Balancer<br/>internet-facing, multi-AZ"]
      NAT["NAT Gateway<br/>single, in ap-south-1a"]
    end
    subgraph AZA["Private subnet 10.20.160.0/19 — ap-south-1a"]
      N1["EC2 t3.medium node<br/>no public IP"] --- P1["orders-api pod"]
    end
    subgraph AZC["Private subnet 10.20.96.0/19 — ap-south-1c"]
      N2["EC2 t3.medium node<br/>no public IP"] --- P2["orders-api pod"]
    end
  end

  ALB -->|"target-type: ip<br/>straight to pod IP:8080"| P1
  ALB --> P2
  N1 & N2 -->|"all egress"| NAT
  NAT --> ECR[("Amazon ECR<br/>image pull, scan on push")]
  NAT --> CW["CloudWatch<br/>Container Insights"]
  CP["EKS control plane<br/>AWS-managed, 3 AZs"] --> N1 & N2
  P1 & P2 -.->|"read-only RBAC<br/>(the live dashboard)"| CP
  HPA["HPA + metrics-server"] -.->|"scales 2-8"| P1 & P2
  LBC["AWS LB Controller<br/>IRSA role"] -.->|"creates / updates"| ALB
```

| Layer | Where it runs | Why there |
|---|---|---|
| ALB, NAT, Internet Gateway | **Public** subnets, one per AZ | The ALB needs a public IP to accept internet traffic; the NAT needs one to reach the internet on behalf of private nodes |
| EC2 worker nodes and pods | **Private** subnets, `ap-south-1a` and `ap-south-1c` | No public IP, so nothing can reach a node directly. Inbound arrives only via the ALB |
| EKS control plane | AWS-managed, spread over 3 AZs | AWS runs and patches it; it survives an AZ loss on its own |

eksctl created public **and** private subnets in all three AZs (`1a`, `1b`, `1c`). The node group uses `1a` and `1c`; the `1b` pair stays empty and is there for growth.

The dotted line back to the control plane is the dashboard: each pod reads pods, nodes, the Deployment and the HPA through a read-only service account, which is how the board renders live state.

**How a request flows:** client → ALB (public subnets) → pod IP directly (VPC CNI, `target-type: ip`) → container port 8080. Nodes sit in **private subnets** and reach ECR and the internet through the NAT gateway.

### High availability and scalability decisions

| Decision | Setting | Why | Limit of it |
|---|---|---|---|
| Spread pods over AZs | `topologySpreadConstraints`, `maxSkew: 1` on `topology.kubernetes.io/zone` | One AZ failing leaves half the pods serving instead of all of them | `whenUnsatisfiable: ScheduleAnyway` — spread is preferred, not enforced, so a scale-up never blocks on it |
| Never drop below desired capacity | `maxSurge: 1`, `maxUnavailable: 0` | A new pod must pass readiness before an old one is removed, so a release cannot reduce serving capacity | Rollouts are slower, and two versions run side by side briefly |
| Survive node drains | PodDisruptionBudget `minAvailable: 1` | A node upgrade or drain cannot evict the last pod | With 2 replicas it permits only one voluntary eviction at a time |
| Scale on demand | HPA, 2–8 replicas, 50% CPU of request, `scaleUp` 2 pods / 15s | Minimum 2 means a replica loss is never an outage; the ceiling of 8 fits on two t3.mediums at 100m requests | CPU only. Latency or queue depth would need custom metrics |
| Hold steady when idle | 60s scale-in stabilisation window | Stops the autoscaler flapping on brief dips | Scale-in lags the drop in load by about a minute |
| Replace failed nodes | Managed node group, min 2 / max 4 | The ASG notices an unhealthy EC2 instance and replaces it without us | Node *count* does not grow with pending pods — that needs Cluster Autoscaler or Karpenter |
| Route only to healthy pods | ALB health check on `/ready`, `target-type: ip` | A pod that stops passing readiness is pulled from the target group within seconds | Registration lags pod readiness by a few seconds, which is the cause of the 2 failed requests in our traffic log |
| Keep the control plane out of scope | EKS managed control plane | Replicated across 3 AZs and patched by AWS | Costs $0.10/hr |

**The one deliberate single point of failure** is the single NAT gateway. If `ap-south-1a` fails, pods in `1c` keep serving traffic through the ALB but lose outbound internet, so image pulls and CloudWatch shipping stop. Production fix: `nat.gateway: HighlyAvailable`, one per AZ.

### Mapping to the Well-Architected pillars
| Pillar | What this project does |
|---|---|
| Operational Excellence | Everything is in code (eksctl config / CloudFormation, manifests, scripts, CI pipeline), with change-cause annotations on each rollout |
| Security | Nodes in private subnets, IRSA least-privilege role for the LB controller, IMDSv2 only, non-root distroless image, read-only root FS, all capabilities dropped, PSA `restricted` namespace, ECR scan on push and KMS encryption, encrypted EBS, GitHub OIDC (no static keys) |
| Reliability | 2+ replicas spread across AZs, readiness/liveness probes, `maxUnavailable: 0` rolling updates, PodDisruptionBudget, graceful SIGTERM shutdown, managed node group auto-replaces failed nodes |
| Performance Efficiency | HPA on CPU (50% of request), ALB routes straight to pod IPs |
| Cost Optimization | t3.medium × 2, a single NAT gateway, 7-day log retention, a teardown script, tags on every resource |
| Sustainability | Scale-in when idle, small distroless image (~10 MB) |

### Design decisions and trade-offs
- **eksctl rather than Terraform:** eksctl generates CloudFormation stacks, so it still counts as IaC, and it sets up OIDC/IRSA and the node group in a single file. Terraform would give better state management across many environments.
- **Managed node group rather than Fargate:** you can see the EC2 nodes, DaemonSets (the Container Insights agent) work, and it is cheaper for steady load. Fargate removes node management but has no DaemonSets.
- **ALB Ingress rather than `Service type=LoadBalancer`:** you get L7 routing and health checks on `/ready`, and one ALB can serve many services.
- **Single NAT rather than one per AZ:** this saves cost for a demo. In production you would use `HighlyAvailable` so an AZ failure doesn't cut off egress.
- **Rolling update rather than blue-green/canary:** it is built into Kubernetes and needs no extra tooling. With `maxSurge 1 / maxUnavailable 0` and readiness gating, a bad release never takes traffic.

## 3. The dashboard

![The board during a load test: the HPA has scaled to 8 pods and is holding at the ceiling, with every pod pinned at its 250m CPU limit](docs/img/dashboard-hpa-scaled.png)

Opening the ALB URL gives a live board of the deployment, refreshed every 2 seconds:

- **Replica strip** — one block per pod, with dashed slots showing the headroom up to `maxReplicas`. Blocks appear as the HPA scales out and fade as pods terminate. The bar inside each block is that pod's CPU against its 250m limit.
- **Autoscaler** — current CPU utilisation against the 50% target, the replica range, and what the HPA wants right now.
- **Rollout** — revision number, change-cause, `updated/desired`, and the surge/unavailable settings, so a stalled bad release is obvious.
- **Nodes** — which worker nodes exist, their AZ, and how many pods each holds (the AZ-spread evidence).
- **Pods** — node, zone, image version, CPU, memory, restart count and state per pod.
- **What changed** — a running log built by diffing each reading against the last: pods scheduled, readiness gained or lost, restarts, scale events, rollout transitions.
- **Run a demo** — three buttons that trigger the autoscaling and self-healing demos without leaving the page.

Mid-scale-up is the clearest moment to point at: the amber-capped blocks are pods that exist but have not passed readiness yet, so the ALB is not sending them traffic.

![Six pods ready and two still starting, with the replica step-line climbing in the timeline](docs/img/dashboard-scaling-up.png)

The log is the part worth watching during a demo, because it narrates what the cluster did and when:

![The event log recording two rollouts and the autoscaler scaling in from 8 to 5 to 2 replicas as CPU fell](docs/img/dashboard-event-log.png)

### How it reads the cluster
The pod runs under the `orders-api` service account, bound to a read-only Role (pods, deployments, replicasets, HPAs, pod metrics) and a ClusterRole for nodes — `k8s/06-rbac.yaml`. The Go code calls the API server directly over HTTPS with the projected service-account token, so there is **no client-go dependency**; the image stays a single static binary on distroless. The HTML, CSS and JS are compiled in with `//go:embed` and reference no CDN, which a unit test enforces.

### How the load test works
Generating load from a browser leaves HPA-created pods idle, so utilisation sags and the autoscaler oscillates. Instead the pod that receives `/api/load/start` becomes a coordinator: it lists its siblings through the Kubernetes API and tells each one, pod IP to pod IP, to burn CPU — then re-fans-out every 5 seconds so pods the HPA adds mid-test are enrolled too. Every burn carries its own deadline, so a lost coordinator can never leave the cluster pinned at full CPU.

> The `/crash`, `/api/demo/*` and `/api/load/*` endpoints deliberately damage pods, and the ALB is internet-facing. They are gated behind `DEMO_MODE`, which `k8s/01-deployment.yaml` sets to `true` for this demo; a production deployment would set it to `false`.

## 4. Repository layout
```
app/                Go service + embedded dashboard, tests, multi-stage Dockerfile (distroless, non-root)
  main.go             routes, probes, demo endpoints, graceful shutdown
  k8s.go              dependency-free Kubernetes API client -> cluster snapshot
  load.go             CPU burner and the pod-to-pod load fan-out
  ui.go, static/      the embedded board (HTML/CSS/JS, no CDN)
cluster/cluster.yaml  eksctl ClusterConfig (VPC, node group, OIDC, IRSA, logging)
k8s/                Namespace, Deployment (probes, resources), Service, Ingress, HPA, PDB, RBAC
scripts/            00 check tools → 01 cluster → 02 build/push → 03 deploy → 04/05/06 demos → 99 teardown
.github/workflows/  CI/CD: test → build → push ECR → rolling deploy → auto-rollback
PROOF_OF_WORK.md    Contribution split, service choices vs alternatives, challenges hit and fixed
```

## 5. Prerequisites
AWS CLI v2 (run `aws configure` with a user that has admin rights for the lab), eksctl, kubectl, Helm 3, Docker with buildx. Check them with:
```bash
chmod +x scripts/*.sh
./scripts/00-check-tools.sh
```

## 6. Run it

| Step | Command | Time |
|---|---|---|
| 1. Create EKS cluster and managed node group | `./scripts/01-create-cluster.sh` | ~20 min |
| 2. Build and push images to ECR | `./scripts/02-build-push.sh v1 && ./scripts/02-build-push.sh v2` | ~3 min |
| 3. Deploy Deployment/Service/Ingress/HPA/PDB | `./scripts/03-deploy.sh v1` | ~3 min |
| 4. Self-healing demo | `./scripts/04-demo-self-healing.sh` | ~1 min |
| 5. HPA scaling evidence | `./scripts/05-demo-hpa.sh` (writes `hpa-evidence.log`) | ~6 min |
| 6. Rolling update and rollback | `./scripts/06-demo-rollout.sh` | ~3 min |
| 7. **Tear down** | `./scripts/99-teardown.sh` | ~15 min |

The dashboard is the ALB URL itself, so step 3 prints the link you demo from.

Useful commands while you demo:
```bash
kubectl get nodes -L topology.kubernetes.io/zone
kubectl -n demo get pods -o wide -w
kubectl -n demo get hpa -w
kubectl -n demo rollout history deploy/orders-api
kubectl -n demo describe pod <pod>          # shows probe events
curl http://<ALB-DNS>/api/info             # shows version and which pod answered
open http://<ALB-DNS>/                     # the live board
```

## 7. Evidence from a live run

Captured from a real cluster in `ap-south-1` (2 × t3.medium, Kubernetes 1.37). Raw logs are in `docs/`.

### Autoscaling — `docs/hpa-evidence.log`
Load is applied to every pod, CPU crosses the 50% target, and the HPA adds pods two at a time:

| Time | CPU vs target | Replicas |
|---|---|---|
| 23:07:12 | 3% / 50% | 2 *(baseline)* |
| 23:07:55 | 154% / 50% | 4 |
| 23:08:06 | 251% / 50% | 6 |
| 23:08:27 | 250% / 50% | 8 *(ceiling)* |

**2 → 8 pods in 75 seconds**, which matches `behavior.scaleUp` of 2 pods per 15s. Every pod sat at ~250m — exactly its CPU limit, so the limit is being enforced — and the 8 pods landed 4 per node across `ap-south-1a` and `ap-south-1c`, which is `topologySpreadConstraints` working. After the load stops, scale-in waits out the 60s stabilisation window and returns to 2.

### Rolling update and rollback — `docs/rollout-demo.log`
```
Step 1  v1 -> v2                 rollout completed
Step 2  bad release (readiness broken)
        orders-api-79f89598c5-cbxq5   0/1   Running   <- never Ready, never served traffic
        error: timed out waiting for the condition   <- stuck, as designed
Step 3  kubectl rollout undo     recovered
```
`maxUnavailable: 0` plus readiness gating means the broken version never takes traffic — the rollout stalls instead of causing an outage. Requests through the ALB during the whole exercise (`docs/rollout-traffic-sample.log`): **18 × v1, 114 × v2, 2 failed**. The two failures were 2-second `curl` timeouts around ALB target registration rather than confirmed 5xx responses, so the honest claim is *132 of 134 requests served across two version changes*, not perfect zero-downtime.

### CI/CD pipeline — `docs/cicd-evidence.log`
A push to `main` (commit `9cd77fa`) ran the full pipeline with no human involvement:
```
ECR          9cd77fa pushed by the pipeline, 3.5 MB
Deployment   .../orders-api:9cd77fa
change-cause ci 9cd77fa            <- written by CI, not by hand
revision 12  ci 9cd77fa
ALB serving  {"version":"9cd77fa", "ready":true}
```
The last line is the pipeline's own verification step: a green `kubectl rollout status` only proves pods reached Ready, so the workflow polls `/api/info` through the load balancer until it reports the deployed SHA, and rolls back if it never does.

**One gotcha worth recording.** The deploy role initially failed with `Not authorized to perform sts:AssumeRoleWithWebIdentity` despite a trust policy matching every published example. CloudTrail revealed the real subject claim:
```
repo:ikshantshukla123@188193958/EKS@1495223119:ref:refs/heads/main
```
GitHub embeds immutable numeric owner and repository IDs, not the `repo:owner/name:...` form the AWS and GitHub quickstarts show, so the `StringLike` pattern never matched. `scripts/08-setup-cicd.sh` now trusts both forms.

### Self-healing — `docs/self-healing-evidence.log`
Kubernetes self-heals at two different layers, and the demo shows both.

**Delete a pod** → the ReplicaSet sees `desired != actual` and creates a *replacement*: new name, new IP.

**Break the liveness probe** → the kubelet restarts the *container in place*: same pod name, same IP, restart count increments.
```
orders-api-6c54986c67-nsg7f   1/1   Running   0            38s
orders-api-6c54986c67-nsg7f   0/1   Running   1 (3s ago)   43s   <- restarted
orders-api-6c54986c67-nsg7f   1/1   Running   1 (9s ago)   49s   <- back in service

Warning  Unhealthy  42s (x3 over 62s)  kubelet  Liveness probe failed: HTTP probe failed with statuscode: 500
Normal   Killing    42s                kubelet  Container orders-api failed liveness probe, will be restarted
```
Note `x3` — `failureThreshold: 3` means three consecutive failures before the kubelet acts, which is why the restart lands ~30s after the probe starts failing rather than immediately.

## 8. Monitoring and alerting
Metrics nobody looks at are not monitoring, so this covers both halves. `./scripts/07-setup-monitoring.sh you@example.com` provisions all of it as code.

- **Container Insights** — cluster, node, pod and container CPU and memory.
- **Custom dashboard** `eks-demo-overview` — running pods against CPU utilisation with the 50% HPA target drawn as an annotation, container restarts, node resources, and cluster health on one screen.
- **CloudWatch Logs** — `/aws/containerinsights/eks-demo/application` for app logs, `/aws/eks/eks-demo/cluster` for control-plane logs (api, audit, authenticator).
- **Three alarms**, all notifying an SNS topic with an email subscription:

| Alarm | Fires when | Why that threshold |
|---|---|---|
| `eks-demo-orders-api-high-cpu` | pod CPU > 70% for **2** consecutive minutes | Two periods, not one, so a brief spike doesn't page anyone — the HPA is expected to absorb those itself |
| `eks-demo-orders-api-container-restarts` | any container restart | Self-healing working is good news, but repeated healing means the liveness probe is masking a real bug |
| `eks-demo-failed-nodes` | a node leaves `Ready` | The node group replaces it automatically, but capacity is reduced until it does |

## 9. Cost estimate (ap-south-1, on-demand; check the figures in the AWS Pricing Calculator)
| Item | Approx. hourly |
|---|---|
| EKS control plane | $0.10 |
| 2 × t3.medium nodes | ~$0.09 |
| NAT gateway (plus data) | ~$0.06 |
| ALB | ~$0.03 |
| **Total** | **~$0.28/hr**, so a 4-hour session costs roughly $1–1.5 |

Every resource is tagged `project=eks-microservice-demo`. Run `99-teardown.sh` right after the demo.

## 10. CI/CD pipeline
`.github/workflows/deploy.yml` runs on every push to `main`: `go vet` and `go test` → build the image tagged with the git SHA → push to ECR → `kubectl set image` → `rollout status` → **automatic `rollout undo` if the rollout fails**. Artifacts are versioned by commit SHA, so every deploy is traceable to a commit and the ECR repository is set to immutable tags.

**No long-lived AWS keys are stored in GitHub.** Authentication uses OIDC federation: GitHub mints a short-lived token for the workflow run, AWS verifies it against the registered identity provider, and issues temporary credentials. The setup is in `scripts/08-setup-cicd.sh`, which creates:

| Resource | Purpose |
|---|---|
| IAM OIDC provider for `token.actions.githubusercontent.com` | Lets AWS trust tokens minted by GitHub Actions |
| Role `github-actions-eks-demo` | Assumed only by workflows in this repo, enforced by a `sub` condition on the trust policy |
| Inline policy | ECR push limited to **this one repository**, plus `eks:DescribeCluster` on **this one cluster** |
| EKS access entry | `AmazonEKSEditPolicy` scoped to the **`demo` namespace only**, so CI cannot touch `kube-system` |

The only thing stored in GitHub is the role ARN, as the repo secret `AWS_DEPLOY_ROLE_ARN` — not a credential, and useless to anyone outside this repo because the trust policy pins the `sub` claim.

## 11. Troubleshooting
- **Pods `ImagePullBackOff` / `exec format error`:** you built on an ARM Mac without `--platform linux/amd64`. The script already sets it.
- **Ingress has no ADDRESS:** run `kubectl -n kube-system logs deploy/aws-load-balancer-controller`. Usually the controller isn't running yet.
- **HPA shows `<unknown>` and never recovers, `kubectl top` says "Metrics API not available":** on EKS 1.33+ metrics-server ships as a **managed add-on** and is already installed. Applying the upstream `components.yaml` on top of it fails on an immutable selector *and* overwrites the `v1beta1.metrics.k8s.io` APIService on the way through, which takes the metrics API down for good. Repair with `aws eks update-addon --addon-name metrics-server --resolve-conflicts OVERWRITE`, then wait for the APIService to report `Available=True`. `01-create-cluster.sh` now uses the add-on instead.
- **Every new pod is rejected with `violates PodSecurity "restricted:latest"` naming a container you never wrote:** the `amazon-cloudwatch-observability` add-on enables **Application Signals**, whose webhook injects an `opentelemetry-auto-instrumentation-*` container that doesn't set `allowPrivilegeEscalation=false` or drop capabilities — which the `restricted` namespace forbids. Running pods are untouched, so the cluster looks healthy while *every rollout and scale-up silently fails*; the symptom is a new ReplicaSet stuck at `DESIRED 1 / CURRENT 0` until the progress deadline expires. Fix: `aws eks update-addon --addon-name amazon-cloudwatch-observability --configuration-values '{"applicationSignals":{"enabled":false}}' --resolve-conflicts OVERWRITE`. Container Insights metrics and logs are unaffected — they come from the cloudwatch-agent DaemonSet.
- **A rollout "succeeds" but the version never changes:** check `kubectl -n demo describe rs <new-rs>` for `FailedCreate` events. `kubectl rollout status` reports a progress-deadline timeout, which reads like slowness but is usually an admission rejection.
- **Teardown hangs on the VPC:** an ALB or ENI is still around. Delete the load balancer in EC2 → Load Balancers, then re-run.
