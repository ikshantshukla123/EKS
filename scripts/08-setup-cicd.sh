#!/usr/bin/env bash
# Wire GitHub Actions to AWS using OIDC federation - no long-lived keys.
#
# How this works, and why it is better than an access key:
#
#   1. GitHub mints a short-lived JSON Web Token for each workflow run, with
#      claims describing the repo, branch and event.
#   2. AWS is told to trust GitHub's OIDC issuer (the identity provider below).
#   3. The role's TRUST POLICY pins the "sub" claim to this repository, so a
#      workflow in anyone else's repo cannot assume it even though the issuer
#      is public.
#   4. STS hands back credentials that expire in an hour.
#
# Nothing secret is stored in GitHub - only the role ARN, which is useless
# without a matching token from this exact repo.
#
# Usage:  ./scripts/08-setup-cicd.sh <github-owner>/<repo>
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/env.sh

REPO="${1:-}"
if [ -z "$REPO" ]; then
  echo "Usage: $0 <github-owner>/<repo>    e.g. $0 ikshantshukla123/EKS"; exit 1
fi
ROLE_NAME="github-actions-${CLUSTER_NAME}"
ISSUER="token.actions.githubusercontent.com"
PROVIDER_ARN="arn:aws:iam::${ACCOUNT_ID}:oidc-provider/${ISSUER}"

echo ">> 1/4 OIDC identity provider for GitHub"
if aws iam get-open-id-connect-provider --open-id-connect-provider-arn "$PROVIDER_ARN" >/dev/null 2>&1; then
  echo "   already exists"
else
  aws iam create-open-id-connect-provider \
    --url "https://${ISSUER}" --client-id-list sts.amazonaws.com \
    --thumbprint-list 6938fd4d98bab03faadb97b34396831e3780aea1 >/dev/null
  echo "   created"
fi

echo ">> 2/4 Deploy role, trusted only by $REPO"
TRUST=$(cat <<JSON
{"Version":"2012-10-17","Statement":[{
  "Effect":"Allow",
  "Principal":{"Federated":"${PROVIDER_ARN}"},
  "Action":"sts:AssumeRoleWithWebIdentity",
  "Condition":{
    "StringEquals":{"${ISSUER}:aud":"sts.amazonaws.com"},
    "StringLike":{"${ISSUER}:sub":"repo:${REPO}:*"}
  }}]}
JSON
)
if aws iam get-role --role-name "$ROLE_NAME" >/dev/null 2>&1; then
  aws iam update-assume-role-policy --role-name "$ROLE_NAME" --policy-document "$TRUST"
  echo "   trust policy updated"
else
  aws iam create-role --role-name "$ROLE_NAME" \
    --description "GitHub Actions deploy role for ${REPO} (OIDC, no static keys)" \
    --assume-role-policy-document "$TRUST" >/dev/null
  echo "   created"
fi

echo ">> 3/4 Permissions - this ECR repository and this cluster only"
# Deliberately NOT AmazonEC2ContainerRegistryPowerUser: that grants push to
# every repository in the account. Scoping to one ARN is the least-privilege
# version of the same thing.
aws iam put-role-policy --role-name "$ROLE_NAME" --policy-name "deploy-${APP}" \
  --policy-document "$(cat <<JSON
{"Version":"2012-10-17","Statement":[
 {"Sid":"EcrLogin","Effect":"Allow","Action":"ecr:GetAuthorizationToken","Resource":"*"},
 {"Sid":"EcrPushPullThisRepoOnly","Effect":"Allow",
  "Action":["ecr:BatchCheckLayerAvailability","ecr:InitiateLayerUpload","ecr:UploadLayerPart",
            "ecr:CompleteLayerUpload","ecr:PutImage","ecr:BatchGetImage","ecr:GetDownloadUrlForLayer"],
  "Resource":"arn:aws:ecr:${REGION}:${ACCOUNT_ID}:repository/${ECR_REPO}"},
 {"Sid":"DescribeThisClusterOnly","Effect":"Allow","Action":"eks:DescribeCluster",
  "Resource":"arn:aws:eks:${REGION}:${ACCOUNT_ID}:cluster/${CLUSTER_NAME}"}
]}
JSON
)"
echo "   inline policy attached"

echo ">> 4/4 Kubernetes access, scoped to the ${NAMESPACE} namespace"
# An IAM role alone cannot talk to the Kubernetes API - that is RBAC, a
# separate authorisation layer. An access entry is the modern way to map an
# IAM principal to Kubernetes permissions (it replaces editing aws-auth).
ROLE_ARN="arn:aws:iam::${ACCOUNT_ID}:role/${ROLE_NAME}"
aws eks create-access-entry --cluster-name "$CLUSTER_NAME" --region "$REGION" \
  --principal-arn "$ROLE_ARN" --type STANDARD >/dev/null 2>&1 || echo "   access entry already exists"
aws eks associate-access-policy --cluster-name "$CLUSTER_NAME" --region "$REGION" \
  --principal-arn "$ROLE_ARN" \
  --policy-arn arn:aws:eks::aws:cluster-access-policy/AmazonEKSEditPolicy \
  --access-scope "type=namespace,namespaces=${NAMESPACE}" >/dev/null
echo "   AmazonEKSEditPolicy on namespace ${NAMESPACE} (CI cannot touch kube-system)"

cat <<EOF

Done. One manual step remains, because only you can write to your repo:

  1. Open  https://github.com/${REPO}/settings/secrets/actions
  2. "New repository secret"
  3. Name:   AWS_DEPLOY_ROLE_ARN
     Value:  ${ROLE_ARN}

Then push to main and watch https://github.com/${REPO}/actions
EOF
