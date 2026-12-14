# Proof of Work — Microservice Deployment on Amazon EKS

Project: `orders-api` on Amazon EKS (`eks-demo`, `ap-south-1`)
Repository: `github.com/ikshantshukla123/EKS`
Date of this record: 14 December 2026

This document records **who built what**, **why each AWS service was chosen over its
alternative**, and **what actually broke during the build and how it was diagnosed**.
The architecture itself is in [README.md](README.md); the raw evidence logs are in
[`docs/`](docs/).

---

## 1. Contribution split

| Area | Owner | What that covered |
|---|---|---|
| **Microservices** | **Ikshant Shukla** | The Go `orders-api` service (`app/main.go`): routes, `/healthz` and `/ready` probe endpoints, graceful SIGTERM shutdown, the demo endpoints behind `DEMO_MODE`. The dependency-free Kubernetes API client (`app/k8s.go`) that builds the live cluster snapshot. The CPU burner and pod-to-pod load fan-out (`app/load.go`). The embedded live dashboard (`app/ui.go`, `app/static/`). Unit tests (`app/main_test.go`) and the multi-stage distroless Dockerfile. |
| **AWS setup** | **Ikshant Shukla** | The whole cloud footprint: `cluster/cluster.yaml` (VPC across two AZs, public/private subnets, single NAT, managed node group, OIDC provider, IRSA role for the AWS Load Balancer Controller, control-plane logging). ECR repository with scan-on-push, immutable tags and KMS encryption. The AWS Load Balancer Controller install and ALB Ingress. CloudWatch Container Insights, the `eks-demo-overview` dashboard and the three alarms with SNS email notification (`scripts/07-setup-monitoring.sh`). All Kubernetes manifests in `k8s/` (Deployment with probes, resources and security context, Service, Ingress, HPA, PDB, read-only RBAC) and the operational scripts `00`–`07` and `99-teardown.sh`. |
| **GitHub Actions / CI-CD** | **Harshit Tomar** | `.github/workflows/deploy.yml` end to end: the `test` → `build-push` → `deploy` job graph, running `go vet`/`go test` on pull requests as well as on `main`, SHA-based image tagging, the `concurrency` group that queues overlapping pushes instead of racing them, pinning `kubectl` with `azure/setup-kubectl` rather than relying on the runner image, the ALB verification step that polls `/api/info` for the deployed SHA, and automatic `kubectl rollout undo` when either the rollout or the verification fails. Also `scripts/08-setup-cicd.sh`: the GitHub OIDC identity provider, the `github-actions-eks-demo` role and its trust policy, the least-privilege inline policy (ECR push to one repository, `eks:DescribeCluster` on one cluster), and the EKS access entry scoped to the `demo` namespace. |

**A note on `git log`.** Much of the work was committed from a single shared machine, so
the commit author on most commits reads `ikshantshukla123` regardless of who wrote the
change. The table above is the authoritative record of authorship, not the git metadata.

---

## 2. Service choices and the alternatives that were rejected

Each row is a decision that had a real alternative, the reason the alternative lost, and
what was given up by not taking it.

### Compute and orchestration

| Decision | Alternative considered | Why this one | What we gave up |
|---|---|---|---|
| **Amazon EKS** | **Amazon ECS** (and plain EC2 + Docker) | The brief is to evaluate *Kubernetes* on AWS. EKS gives the standard Kubernetes API, so probes, HPA, Deployments, RBAC and Helm all work as documented and the manifests are portable to any other Kubernetes. ECS has none of that vocabulary — its scaling, health checks and task definitions are AWS-specific. | $0.10/hr for the control plane that ECS does not charge, and noticeably more operational complexity. |
| **Managed node group** | **Fargate profiles**, or self-managed ASG | We need DaemonSets: Container Insights ships metrics and logs from a `cloudwatch-agent` DaemonSet, which Fargate does not support. Managed nodes are also visible EC2 instances, which makes node-level self-healing and AZ spread demonstrable. Against self-managed, AWS handles AMI upgrades and draining for us. | Fargate's "no nodes to patch" model. We still own node upgrades, just with AWS automating the mechanics. |
| **2 × t3.medium** | Larger instances, or Spot | Two nodes is the minimum that proves multi-AZ spread; t3.medium has enough allocatable CPU for 8 pods at 100m requests. On-demand because a Spot reclaim mid-demo would be indistinguishable from a bug. | Spot would have cut node cost ~70%. |

### Networking and exposure

| Decision | Alternative considered | Why this one | What we gave up |
|---|---|---|---|
| **ALB Ingress** via AWS Load Balancer Controller | **`Service type=LoadBalancer`** (NLB/CLB) | L7: path and host routing, and HTTP health checks aimed specifically at `/ready`. One ALB can front many services, where `type=LoadBalancer` creates one load balancer per service. | NLB's lower latency and static IPs; a controller add-on to maintain. |
| **`target-type: ip`** | **`target-type: instance`** (NodePort) | The VPC CNI gives every pod a real VPC IP, so the ALB can register pod IPs directly. That removes the NodePort/kube-proxy hop and makes health checks reflect the actual pod rather than the node. | Nothing meaningful at this scale; it does consume VPC IP space faster. |
| **Nodes in private subnets** | Public subnets with public IPs | No inbound path to the nodes at all — traffic can only arrive through the ALB. Smaller attack surface, and it is what a production account would look like. | A NAT gateway becomes mandatory (~$0.06/hr), which public nodes would not need. |
| **Single NAT gateway** | **`nat.gateway: HighlyAvailable`** (one per AZ) | Cost, for a short-lived demo cluster. | AZ-fault tolerance for *egress*: if `ap-south-1a` fails, pods in the other AZ lose outbound internet. This is the one deliberate single point of failure in the design and is called out as such. |

### Identity and access

| Decision | Alternative considered | Why this one | What we gave up |
|---|---|---|---|
| **IRSA** for the LB controller | Attaching ALB permissions to the **node instance role** | Least privilege per pod. With node-role permissions, *every* pod on that node could create load balancers. IRSA scopes the policy to one service account. | Requires the cluster OIDC provider and a trust-policy relationship to reason about. (EKS Pod Identity is the newer, simpler option.) |
| **GitHub OIDC federation** | Long-lived `AWS_ACCESS_KEY_ID` / `SECRET` as repo secrets | No static credential exists to leak or rotate. GitHub mints a short-lived token per workflow run; AWS exchanges it for temporary credentials. The only thing in GitHub is a role ARN, which is useless without a matching `sub` claim. | A one-time, genuinely fiddly setup — see challenge 3. |
| **Read-only RBAC** for the dashboard | Running the dashboard with `cluster-admin`, or shelling out to `kubectl` | The pod can read pods, nodes, deployments, replicasets, HPAs and pod metrics, and nothing else. No writes, no secrets. | Nothing — the board only ever reads. |

### Build, registry and delivery

| Decision | Alternative considered | Why this one | What we gave up |
|---|---|---|---|
| **Amazon ECR** | Docker Hub / GHCR | Same-region pulls (no internet egress for image layers), IAM-native auth so nodes pull with their instance role, scan-on-push, KMS encryption and immutable tags. | Public pullability; ECR is tied to the AWS account. |
| **`eksctl`** | **Terraform**, CloudFormation by hand, or the console | One declarative file produces the VPC, node group, OIDC provider *and* the IRSA role — and it compiles to CloudFormation, so it is still infrastructure as code with a managed rollback path. Console clicking was ruled out by the "reproducible from code" requirement. | Terraform's state file, plan/diff workflow and multi-environment reuse. For a real platform we would use Terraform. |
| **Rolling update** | **Blue-green** or **canary** (Argo Rollouts, weighted target groups) | Built into the Deployment controller, no extra tooling, and with `maxSurge: 1 / maxUnavailable: 0` plus readiness gating a bad release *stalls* instead of serving errors — which the rollout demo proves. | Instant rollback (blue-green) and percentage-based exposure (canary). Rollback here is a second rollout, ~20s. |
| **GitHub Actions** | **AWS CodePipeline / CodeBuild** | The source already lives on GitHub, so there is no repository mirroring step, and OIDC removes the need for stored keys. Workflow config is reviewed in the same pull request as the code it ships. | Staying inside one AWS bill and IAM boundary; CodePipeline would need no cross-account trust at all. |
| **Container Insights** | **Prometheus + Grafana** (or AMP/AMG) | A managed add-on gives cluster, node, pod and container metrics plus log groups with no components for us to run. Alarms and SNS wire straight into it. | PromQL, custom application metrics and Grafana dashboards. The next thing we would add. |
| **Direct REST calls to the Kubernetes API** | **`client-go`** | Five `GET` requests do not justify tens of megabytes of dependencies. `go.mod` stays dependency-free and the final image is one static binary on distroless (~10 MB). | Informers, watches, caching and typed clients. For anything beyond reading, `client-go` is correct. |

---

## 3. Challenges faced and how they were resolved

These are the problems that actually cost time. Each is recorded with the misleading
symptom first, because the symptom is what made them hard.

### 1. The HPA sat at `<unknown>` and never recovered
**Symptom.** `kubectl get hpa` showed `<unknown>/50%` indefinitely and `kubectl top nodes`
returned *"Metrics API not available"*. Worse, the setup script ran under `set -e` and
aborted at that point, so the ALB controller and Container Insights were never installed
either — the failure looked much larger than it was.

**Cause.** EKS 1.33+ ships **metrics-server as a managed add-on**, so it was already
running. The setup script then applied the upstream `components.yaml` on top of it. That
apply failed on an immutable Deployment selector — but on its way through it had already
overwritten the `v1beta1.metrics.k8s.io` APIService object, which took the metrics API
down permanently rather than leaving it as it was.

**Fix.** `aws eks update-addon --addon-name metrics-server --resolve-conflicts OVERWRITE`
to reconcile the add-on, then wait for the APIService to report `Available=True`.
`scripts/01-create-cluster.sh` now installs via the add-on only and never applies the
upstream manifest.

**Lesson.** Check whether the platform already provides a component before installing your
own, and treat a partial `kubectl apply` as potentially destructive — it does not roll back
the objects it already modified.

### 2. A rolling update silently refused to roll
**Symptom.** `kubectl rollout status` reported a progress-deadline timeout, which reads
like slowness. Running pods were healthy, so the cluster looked fine — while *every*
rollout and every HPA scale-up was failing.

**Diagnosis.** `kubectl get rs` showed the new ReplicaSet at `DESIRED 1 / CURRENT 0`. The
pod had never been **created**, so this was an admission failure, not a scheduling one.
`kubectl describe rs` named the culprit: a `violates PodSecurity "restricted:latest"` event
about an `opentelemetry-auto-instrumentation-java` container nobody had written.

**Cause.** The `amazon-cloudwatch-observability` add-on enables **Application Signals**,
whose mutating webhook injects that init container — and the injected container sets
neither `allowPrivilegeEscalation: false` nor `capabilities.drop: [ALL]`, both required by
the `restricted` Pod Security Admission label on the `demo` namespace. Two deliberate
choices of our own fighting each other.

**Fix.** `aws eks update-addon --addon-name amazon-cloudwatch-observability
--configuration-values '{"applicationSignals":{"enabled":false}}' --resolve-conflicts
OVERWRITE`. Container Insights metrics and logs are unaffected because they come from the
`cloudwatch-agent` DaemonSet, not the webhook.

**Lesson.** `DESIRED` vs `CURRENT` on the ReplicaSet tells you immediately whether you are
debugging admission or scheduling. Also: admission webhooks installed by add-ons can
violate the security policy you asked for.

### 3. The CI deploy role could not be assumed
**Symptom.** `Not authorized to perform sts:AssumeRoleWithWebIdentity`, with a trust policy
that matched every published AWS and GitHub example character for character.

**Diagnosis.** CloudTrail showed the actual `sub` claim GitHub had presented:

```
repo:ikshantshukla123@188193958/EKS@1495223119:ref:refs/heads/main
```

GitHub embeds **immutable numeric owner and repository IDs** in the subject, not the plain
`repo:owner/name:ref:...` form the quickstarts document. The `StringLike` condition
therefore never matched anything.

**Fix.** `scripts/08-setup-cicd.sh` now queries the GitHub API for the numeric owner and
repository IDs and writes a trust policy that accepts **both** forms, so it works whichever
format the token carries.

**Lesson.** When a policy that looks right is denied, read the actual claim from CloudTrail
rather than re-reading the documentation.

### 4. Browser-driven load made the HPA oscillate instead of scale
**Symptom.** Driving load through the ALB pushed CPU over target and the HPA added pods —
then utilisation *fell*, because the new pods received almost no traffic while being
averaged into the metric. The HPA scaled back in, and the cycle repeated.

**Fix.** The pod that receives `/api/load/start` becomes a **coordinator**: it lists its
siblings through the Kubernetes API and instructs each one, pod IP to pod IP, to burn CPU,
re-fanning-out every 5 seconds so pods the HPA creates mid-test are enrolled too. Every
burn carries its own deadline, so a lost coordinator can never leave the cluster pinned at
full CPU. Result (`docs/hpa-evidence.log`): a clean **2 → 8 pods in 75 seconds**, matching
`behavior.scaleUp` of 2 pods per 15s, with every pod held at its 250m limit.

### 5. Healthy pods restarting during the load test
**Symptom.** Pods restarted under load for no apparent reason, which looked exactly like
the self-healing demo firing by accident and undermined the scaling evidence.

**Cause.** At its CPU limit the container is cgroup-throttled, so a probe response can take
longer than the **default `timeoutSeconds: 1`**. The probe was timing out on a perfectly
healthy pod, and three consecutive liveness failures restarted the container.

**Fix.** `timeoutSeconds: 2` on both probes, with a comment in `k8s/01-deployment.yaml`
explaining why it is deliberately above the default. Liveness keeps
`failureThreshold: 3`, so a genuine fault still takes ~30s to trigger a restart — visible
as `x3` in the kubelet events in `docs/self-healing-evidence.log`.

### 6. `exec format error` on first deploy
**Symptom.** `ImagePullBackOff`, then `exec format error` in the container log.

**Cause.** The image was built on an ARM Mac; the nodes are x86_64.

**Fix.** `--platform linux/amd64` in `scripts/02-build-push.sh` and in the CI build, so the
architecture is never implicit.

### 7. Re-running CI on an unchanged commit failed the push
**Symptom.** A re-run of the workflow failed at `docker push`.

**Cause.** The ECR repository uses **immutable tags** (deliberately — it is what makes
"every image traces to exactly one commit" true), and the tag is the commit SHA, so the tag
already existed.

**Fix.** The build step calls `aws ecr describe-images` for the SHA first and skips the
build when it is already present. The image for a given SHA is byte-identical by
definition, so skipping is correct rather than a workaround.

### 8. A green rollout that is not actually serving the new version
**Problem.** `kubectl rollout status` returning success only proves pods reached `Ready`.
It says nothing about whether the load balancer has registered them and is routing to the
new version — ALB target registration lags pod readiness by several seconds.

**Fix.** A verification step polls `http://<ALB>/api/info` through the load balancer for up
to 200s and only passes when the reported `version` equals the deployed SHA; otherwise it
runs `kubectl rollout undo` and fails the job. Confirmed in `docs/cicd-evidence.log`:
`{"version":"9cd77fa","ready":true}` served through the ALB, revision 12, change-cause
`ci 9cd77fa` — written by the pipeline, not by hand.

### 9. Concurrent pushes racing onto the same Deployment
**Problem.** Two pushes to `main` in quick succession would run two `kubectl set image`
calls against the same Deployment, interleaving two rollouts.

**Fix.** A `concurrency` group with `cancel-in-progress: false`, so runs queue instead of
racing and a half-finished rollout is never cancelled partway through.

### 10. Teardown leaving the VPC undeletable
**Symptom.** `eksctl delete cluster` hangs on the VPC CloudFormation stack.

**Cause.** The ALB and its ENIs are created by the Load Balancer Controller, not by
eksctl, so deleting the cluster does not remove them — and a VPC with live ENIs cannot be
deleted.

**Fix.** `scripts/99-teardown.sh` deletes the Ingress (and therefore the ALB) and waits
for it to disappear before deleting the cluster. The manual recovery path — delete the
load balancer in EC2 → Load Balancers, then re-run — is documented in README section 11.

---

## 4. What the evidence actually shows

Recorded honestly, including the part that is not perfect:

| Claim | Evidence | Status |
|---|---|---|
| Self-healing at two layers (ReplicaSet replaces a deleted pod; kubelet restarts a failed-liveness container in place) | `docs/self-healing-evidence.log` | Confirmed |
| HPA scales 2 → 8 in 75s at the 50% CPU target, and scales back in after the 60s stabilisation window | `docs/hpa-evidence.log` | Confirmed |
| Pods spread across `ap-south-1a` and `ap-south-1c`, 4 per node at the ceiling | `docs/hpa-evidence.log` | Confirmed |
| A bad release stalls instead of taking traffic (`maxUnavailable: 0` + readiness gating), and `rollout undo` recovers it | `docs/rollout-demo.log` | Confirmed |
| Zero-downtime rolling update | `docs/rollout-traffic-sample.log`: **18 × v1, 114 × v2, 2 failed** across two version changes | **Qualified** — the two failures were 2-second `curl` timeouts around ALB target registration, not confirmed 5xx responses. The honest claim is *132 of 134 requests served*, not perfect zero downtime. |
| CI/CD deploys with no human involvement and verifies through the ALB | `docs/cicd-evidence.log` (run #6, commit `9cd77fa`) | Confirmed |
| No long-lived AWS credentials in GitHub | Only `AWS_DEPLOY_ROLE_ARN` is stored; OIDC trust policy pins the `sub` claim | Confirmed |

---

## 5. What we would change for production

Terraform with remote state instead of eksctl; Karpenter for node provisioning; a NAT
gateway per AZ; HTTPS via ACM on the ALB; GitOps (Argo CD) instead of `kubectl set image`
from CI; canary releases; a private-only API endpoint; alarms routed to PagerDuty rather
than email; NetworkPolicies; `DEMO_MODE=false` so the destructive endpoints do not exist.
