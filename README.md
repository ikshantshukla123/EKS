# Microservice Deployment on Amazon EKS

This project deploys a containerized Go microservice (`orders-api`) on **Amazon EKS** with a **managed node group**. It covers **self-healing** (probes plus the ReplicaSet), **autoscaling** (HPA) and **zero-downtime rolling updates with rollback**. It is exposed through an **ALB Ingress** and monitored with **CloudWatch Container Insights**.

The service also serves a **live cluster board** at `/`, so the behaviour being demonstrated can be watched happening instead of being read out of `kubectl` output. See [the dashboard](#3-the-dashboard).

**Services used:** EKS, ECR, EC2 (managed node group), VPC, IAM (IRSA), Elastic Load Balancing (ALB), CloudWatch Container Insights
**Tools used:** kubectl, eksctl, Docker, Helm, Git, GitHub Actions

---

## 1. Problem statement
The platform team wants to evaluate Kubernetes on AWS. The requirement is to run a containerized service that:
- restarts or replaces unhealthy pods automatically (self-healing),
- scales out under load and back in when idle (HPA),
- ships new versions with no downtime and can be rolled back with one command,
- is reproducible from code (not set up by clicking in the console) and can be torn down cleanly.

## 2. Architecture

```mermaid
flowchart LR
  U[User / curl] -->|HTTP :80| ALB[Application Load Balancer<br/>public subnets, multi-AZ]
  subgraph VPC 10.20.0.0/16
    ALB -->|target-type ip| P1
    ALB --> P2
    subgraph AZ-a [AZ ap-south-1a - private subnet]
      N1[EC2 t3.medium node] --- P1[orders-api pod]
    end
    subgraph AZ-b [AZ ap-south-1b - private subnet]
      N2[EC2 t3.medium node] --- P2[orders-api pod]
    end
    NAT[NAT Gateway] 
  end
  CP[EKS control plane<br/>AWS managed, multi-AZ] --> N1 & N2
  P1 & P2 -.read-only RBAC.-> CP
  N1 & N2 -->|pull image via NAT| ECR[(Amazon ECR<br/>scan on push)]
  N1 & N2 -->|metrics + logs| CW[CloudWatch<br/>Container Insights]
  HPA[HPA + metrics-server] -.scales.-> P1 & P2
  LBC[AWS LB Controller<br/>IRSA role] -.creates.-> ALB
```

The dotted line back to the control plane is the dashboard: each pod reads pods, nodes, the Deployment and the HPA through a read-only service account, which is how the board renders live state.

**How a request flows:** client → ALB (public subnets) → pod IP directly (VPC CNI, `target-type: ip`) → container port 8080. Nodes sit in **private subnets** and reach ECR and the internet through the NAT gateway.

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

Opening the ALB URL gives a live board of the deployment, refreshed every 2 seconds:

- **Replica strip** — one block per pod, with dashed slots showing the headroom up to `maxReplicas`. Blocks appear as the HPA scales out and fade as pods terminate. The bar inside each block is that pod's CPU against its 250m limit.
- **Autoscaler** — current CPU utilisation against the 50% target, the replica range, and what the HPA wants right now.
- **Rollout** — revision number, change-cause, `updated/desired`, and the surge/unavailable settings, so a stalled bad release is obvious.
- **Nodes** — which worker nodes exist, their AZ, and how many pods each holds (the AZ-spread evidence).
- **Pods** — node, zone, image version, CPU, memory, restart count and state per pod.
- **What changed** — a running log built by diffing each reading against the last: pods scheduled, readiness gained or lost, restarts, scale events, rollout transitions.
- **Run a demo** — three buttons that trigger the autoscaling and self-healing demos without leaving the page.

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
VIVA_NOTES.md       Likely questions with short answers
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

## 7. Monitoring
- **CloudWatch → Container Insights** shows cluster, node, pod and container CPU and memory dashboards.
- **CloudWatch Logs:** `/aws/containerinsights/eks-demo/application` holds the app logs, and `/aws/eks/eks-demo/cluster` holds the control-plane logs (api, audit, authenticator).
- Optional alarm: Container Insights metric `pod_cpu_utilization` > 70% for 2 periods → SNS email.

## 8. Cost estimate (ap-south-1, on-demand; check the figures in the AWS Pricing Calculator)
| Item | Approx. hourly |
|---|---|
| EKS control plane | $0.10 |
| 2 × t3.medium nodes | ~$0.09 |
| NAT gateway (plus data) | ~$0.06 |
| ALB | ~$0.03 |
| **Total** | **~$0.28/hr**, so a 4-hour session costs roughly $1–1.5 |

Every resource is tagged `project=eks-microservice-demo`. Run `99-teardown.sh` right after the demo.

## 9. CI/CD (bonus)
`.github/workflows/deploy.yml` runs these stages on every push to `main`: `go test` → build the image tagged with the git SHA → push to ECR → `kubectl set image` → `rollout status` → **automatic `rollout undo` if the rollout fails**.
Setup: create an IAM OIDC identity provider for `token.actions.githubusercontent.com`. Then create a role that trusts your repo and allows ECR push and `eks:DescribeCluster`. Grant that role cluster access with an EKS access entry, then save its ARN as the repo secret `AWS_DEPLOY_ROLE_ARN`.

## 10. Troubleshooting
- **Pods `ImagePullBackOff` / `exec format error`:** you built on an ARM Mac without `--platform linux/amd64`. The script already sets it.
- **Ingress has no ADDRESS:** run `kubectl -n kube-system logs deploy/aws-load-balancer-controller`. Usually the controller isn't running yet.
- **HPA shows `<unknown>`:** metrics-server isn't ready yet. Wait 1–2 minutes and check `kubectl top nodes`.
- **Teardown hangs on the VPC:** an ALB or ENI is still around. Delete the load balancer in EC2 → Load Balancers, then re-run.
