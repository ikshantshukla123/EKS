# Proof of Work — Microservice on Amazon EKS

Project: `orders-api` on Amazon EKS (`eks-demo`, `ap-south-1`)
Repo: `github.com/ikshantshukla123/EKS` · 14 December 2026

This file records **who built what**, **why we picked each AWS service over its
alternative**, and **what broke while building it**. The architecture is in
[README.md](README.md). The raw logs are in [`docs/`](docs/).

---

## 1. Who built what

| Area | Owner | Work |
|---|---|---|
| **Microservices** | **Ikshant Shukla** | The Go `orders-api` service: routes, `/healthz` and `/ready` probes, graceful shutdown, demo endpoints (`app/main.go`). The Kubernetes API client that feeds the live dashboard (`app/k8s.go`). The CPU load generator (`app/load.go`). The dashboard UI (`app/ui.go`, `app/static/`). Unit tests and the multi-stage distroless Dockerfile. |
| **AWS setup** | **Ikshant Shukla** | `cluster/cluster.yaml` — VPC, two AZs, private subnets, NAT, managed node group, OIDC provider, IRSA role. ECR repo with scan-on-push and immutable tags. AWS Load Balancer Controller and the ALB Ingress. CloudWatch Container Insights, the dashboard and three alarms (`scripts/07-setup-monitoring.sh`). All manifests in `k8s/` and scripts `00`–`07` plus `99-teardown.sh`. |
| **GitHub Actions / CI-CD** | **Harshit Tomar** | `.github/workflows/deploy.yml` — the test → build → deploy pipeline, tests on pull requests, images tagged with the commit SHA, queued runs so two pushes cannot clash, pinned `kubectl`, the step that checks the ALB is really serving the new version, and automatic rollback when it is not. Also `scripts/08-setup-cicd.sh` — the GitHub OIDC provider, the IAM role and its trust policy, a least-privilege policy, and EKS access limited to the `demo` namespace. |

**About `git log`:** most commits were made from one shared machine, so the commit
author usually reads `ikshantshukla123` no matter who wrote the change. This table is
the correct record, not the git metadata.

---

## 2. Why these services and not the alternatives

### Compute

| We used | Instead of | Why | Cost of the choice |
|---|---|---|---|
| **EKS** | ECS | The task is to evaluate Kubernetes. EKS gives the real Kubernetes API, so probes, HPA, RBAC and our manifests work anywhere. ECS uses its own AWS-only concepts. | $0.10/hr control plane fee; more to learn. |
| **Managed node group** | Fargate | Container Insights needs a DaemonSet, and Fargate does not run DaemonSets. Real EC2 nodes also let us show AZ spread and node self-healing. | We still own node upgrades, though AWS automates them. |
| **2 × t3.medium, on-demand** | Bigger nodes, or Spot | Two nodes is the minimum that proves multi-AZ. Spot could be reclaimed mid-demo and look like a bug. | Spot would be ~70% cheaper. |

### Networking

| We used | Instead of | Why | Cost of the choice |
|---|---|---|---|
| **ALB Ingress** | `Service type=LoadBalancer` | Works at L7: path routing and health checks on `/ready`. One ALB can serve many services; `type=LoadBalancer` makes one load balancer per service. | An extra controller add-on to maintain. |
| **`target-type: ip`** | `target-type: instance` | The VPC CNI gives each pod a real VPC IP, so the ALB sends traffic straight to the pod. No extra NodePort hop, and health checks test the pod itself. | Uses VPC IP addresses faster. |
| **Private subnets for nodes** | Public subnets | Nothing can reach the nodes directly. Traffic only arrives through the ALB. | Needs a NAT gateway (~$0.06/hr). |
| **One NAT gateway** | One per AZ | Cheaper for a short demo. | If that AZ fails, pods in the other AZ lose internet access. This is the one deliberate weak point. |

### Access and identity

| We used | Instead of | Why | Cost of the choice |
|---|---|---|---|
| **IRSA** for the ALB controller | Permissions on the node role | Only that one service account gets ALB permissions. On the node role, every pod on the node would get them. | Needs an OIDC provider and a trust policy. |
| **GitHub OIDC** | AWS access keys in GitHub secrets | No permanent key exists to leak or rotate. GitHub issues a short-lived token per run and AWS swaps it for temporary credentials. | A fiddly one-time setup — see challenge 3. |
| **Read-only RBAC** for the dashboard | `cluster-admin` | The pod can read pods, nodes, deployments and HPAs, and nothing else. | None — it only reads. |

### Build and delivery

| We used | Instead of | Why | Cost of the choice |
|---|---|---|---|
| **ECR** | Docker Hub / GHCR | Pulls stay inside the region, nodes log in with their IAM role, and we get image scanning, encryption and immutable tags. | Images are private to this AWS account. |
| **eksctl** | Terraform, or the console | One file builds the VPC, node group, OIDC provider and IRSA role, and it runs as CloudFormation, so it still counts as infrastructure as code. The console was ruled out by the "reproducible from code" rule. | No state file or plan/diff. We would use Terraform for real work. |
| **Rolling update** | Blue-green or canary | Built into Kubernetes, no extra tools. With `maxUnavailable: 0` and readiness probes, a bad release stops instead of serving errors. | Rollback takes ~20s instead of being instant. |
| **GitHub Actions** | AWS CodePipeline | The code is already on GitHub, and OIDC means no stored keys. Pipeline changes get reviewed in the same pull request as the code. | Crosses two platforms instead of staying inside AWS. |
| **Container Insights** | Prometheus + Grafana | A managed add-on gives node, pod and container metrics plus logs, with nothing for us to run. Alarms plug straight in. | No PromQL or custom app metrics. This is what we would add next. |
| **Plain HTTP calls to the Kubernetes API** | `client-go` | Five GET requests do not need a large library. `go.mod` stays empty and the image stays one small static binary. | No watches or caching. For writing to the API, `client-go` is the right tool. |

---

## 3. What went wrong and how we fixed it

### 1. The HPA showed `<unknown>` forever
`kubectl top` said *"Metrics API not available"*. The setup script also stopped at that
point, so the ALB controller and monitoring never installed either.

EKS 1.33+ already ships metrics-server as an add-on. Our script installed the upstream
copy on top of it, which failed — but not before overwriting the metrics APIService and
breaking the metrics API for good.

**Fix:** reconcile the add-on with `--resolve-conflicts OVERWRITE`, and stop applying the
upstream file. **Lesson:** check what the platform already installs before installing your
own, and remember a failed `kubectl apply` does not undo what it already changed.

### 2. A rolling update that never rolled
`kubectl rollout status` timed out, which looks like slowness. Running pods were fine, so
the cluster seemed healthy — while every rollout and every scale-up was failing.

`kubectl get rs` showed the new ReplicaSet at `DESIRED 1 / CURRENT 0`: the pod was never
created, so this was an admission problem, not a scheduling one. `describe rs` showed the
reason — the Container Insights add-on turns on Application Signals, which injects an extra
container that does not meet the `restricted` Pod Security rules on our namespace. Two of
our own settings were fighting each other.

**Fix:** turn off Application Signals on the add-on. Metrics and logs still work because
they come from the agent DaemonSet. **Lesson:** `DESIRED` vs `CURRENT` tells you straight
away whether the problem is admission or scheduling.

### 3. CI could not assume the AWS role
AWS returned `Not authorized to perform sts:AssumeRoleWithWebIdentity`, even though the
trust policy matched the official examples exactly. CloudTrail showed the real claim:

```
repo:ikshantshukla123@188193958/EKS@1495223119:ref:refs/heads/main
```

GitHub puts numeric owner and repo IDs in the subject, not the plain `repo:owner/name:...`
form the guides show, so our pattern matched nothing.

**Fix:** `scripts/08-setup-cicd.sh` looks up the numeric IDs and trusts both formats.
**Lesson:** when a correct-looking policy is denied, read the actual claim in CloudTrail.

### 4. Load from the browser made the HPA flap
Sending load through the ALB pushed CPU up and the HPA added pods — but the new pods got
almost no traffic, so average CPU dropped and the HPA scaled back in. It cycled.

**Fix:** the pod that receives `/api/load/start` becomes a coordinator. It finds the other
pods through the Kubernetes API and tells each one directly to burn CPU, repeating every
5 seconds so new pods join the test. Each burn has its own expiry, so load can never get
stuck on. Result: a clean **2 → 8 pods in 75 seconds** (`docs/hpa-evidence.log`).

### 5. Healthy pods restarting during the load test
Pods restarted under load for no clear reason, which looked like the self-healing demo
firing by accident.

At its CPU limit the container is throttled, so a probe reply can take longer than the
default 1-second timeout. The probe was failing on a healthy pod, and three failures in a
row restart the container.

**Fix:** `timeoutSeconds: 2` on both probes, with a comment saying why. Liveness still
needs 3 failures, so a real fault takes about 30s to trigger a restart.

### 6. `exec format error` on the first deploy
The image was built on an ARM Mac; the nodes are x86_64. **Fix:** build with
`--platform linux/amd64` everywhere, so the architecture is never left to chance.

### 7. Re-running the pipeline failed at `docker push`
The ECR repo uses immutable tags and the tag is the commit SHA, so the tag already
existed. **Fix:** the build step checks ECR for that SHA first and skips the build. The
image for a given commit is identical anyway, so skipping is correct.

### 8. A green rollout that was not actually serving
`kubectl rollout status` only proves pods became Ready. It does not prove the ALB has
registered them, and registration lags readiness by a few seconds.

**Fix:** the pipeline polls `/api/info` through the ALB until the version matches the
deployed SHA, and rolls back if it never does. Proof in `docs/cicd-evidence.log`:
`{"version":"9cd77fa","ready":true}`, with change-cause `ci 9cd77fa` written by CI.

### 9. Two pushes clashing on one Deployment
Two quick pushes would run two `kubectl set image` calls at once and interleave rollouts.
**Fix:** a concurrency group so runs queue up, and a half-done rollout is never cancelled.

### 10. Teardown stuck on the VPC
`eksctl delete cluster` hangs, because the ALB and its network interfaces were created by
the controller, not eksctl, and a VPC with live interfaces cannot be deleted. **Fix:**
`99-teardown.sh` deletes the Ingress first and waits for the ALB to disappear.

---

## 4. What the evidence shows

| Claim | Evidence | Status |
|---|---|---|
| Self-healing both ways: the ReplicaSet replaces a deleted pod, the kubelet restarts a failed container in place | `docs/self-healing-evidence.log` | Confirmed |
| HPA scales 2 → 8 pods in 75s at the 50% CPU target, and scales back in afterwards | `docs/hpa-evidence.log` | Confirmed |
| Pods spread across two AZs, 4 per node at full scale | `docs/hpa-evidence.log` | Confirmed |
| A bad release stalls instead of taking traffic, and `rollout undo` fixes it | `docs/rollout-demo.log` | Confirmed |
| Zero-downtime rolling update | 18 × v1, 114 × v2, 2 failed (`docs/rollout-traffic-sample.log`) | **Partly** — the 2 failures were `curl` timeouts while the ALB registered targets, not server errors. The honest claim is **132 of 134 requests served** across two version changes. |
| CI deploys with no manual step and verifies through the ALB | `docs/cicd-evidence.log` (run #6, commit `9cd77fa`) | Confirmed |
| No permanent AWS keys in GitHub | Only the role ARN is stored; the trust policy pins the repo | Confirmed |

---

## 5. What we would change for production

Terraform with remote state instead of eksctl. Karpenter for nodes. A NAT gateway per AZ.
HTTPS with an ACM certificate. Argo CD instead of `kubectl set image` from CI. Canary
releases. A private-only API endpoint. Alarms to PagerDuty instead of email.
NetworkPolicies. And `DEMO_MODE=false`, so the destructive demo endpoints do not exist.
