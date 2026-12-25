#!/usr/bin/env bash
# Let hotbed's controller rent AWS servers as cloud nodes: make an IAM user
# that can do no more than that, and give the controller an access key of its.
#
# Usage:
#   scripts/setup-aws-cloud.sh [--profile PROFILE] [--default-network REGION]... [--yes]
#   scripts/setup-aws-cloud.sh --print-policy ACCOUNT_ID CLUSTER_ID
#
# It needs an AWS profile that may manage IAM (default: the AWS CLI's own
# default), and hotbed signed in as an admin of the organization. It says what
# it will do and asks first; run again, it brings the policy up to date and
# replaces the key. It rents nothing and costs nothing.
#
# The user can order only the types below, only in the regions below, only
# tagged as this cluster's, and can end only servers so tagged. PLANS and
# REGIONS are AWS_PLANS and AWS_REGIONS of cf-controller/src/cloud/aws.ts
# (cmd/hotbed's tests hold them to that).
#
# --default-network makes REGION's default VPC, for a region without one:
# cloud nodes are put in it.
set -euo pipefail

PLANS=(r8id.2xlarge r8id.4xlarge r8id.8xlarge c8id.metal-48xl r8id.metal-48xl)
REGIONS=(us-east-1 us-east-2 us-west-2)
ROOT_DISK_GB=64
CANONICAL=099720109477
IMAGE=aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id

die() {
  echo "setup-aws-cloud.sh: $*" >&2
  exit 1
}

# An inline policy of a user may have 2,048 characters, white space aside: so
# one statement keeps it to the regions, rather than each resource's name.
policy() {
  jq -nc --arg tag "hotbed-$2" --argjson disk "$ROOT_DISK_GB" --arg canonical "$CANONICAL" \
    --arg here "arn:aws:ec2:*:$1" --arg image "arn:aws:ssm:*::parameter/$IMAGE" \
    --args '
    ($ARGS.positional | index("in")) as $in
    | $ARGS.positional[:$in] as $plans
    | $ARGS.positional[$in + 1:] as $regions
    | { "aws:RequestTag/hotbed": $tag } as $ordered
    | {
      Version: "2012-10-17",
      Statement: [
        { Effect: "Deny", Action: "*", Resource: "*", Condition: { StringNotEquals: { "aws:RequestedRegion": $regions } } },
        {
          Effect: "Allow",
          Action: [
            "ec2:DescribeInstances", "ec2:DescribeInstanceTypes", "ec2:DescribeVpcs", "pricing:GetProducts",
            "servicequotas:GetServiceQuota", "servicequotas:GetAWSDefaultServiceQuota"
          ],
          Resource: "*"
        },
        { Effect: "Allow", Action: "ssm:GetParameters", Resource: $image },
        {
          Effect: "Allow", Action: "ec2:RunInstances", Resource: "\($here):instance/*",
          Condition: { StringEquals: ($ordered + { "ec2:InstanceType": $plans }) }
        },
        {
          Effect: "Allow", Action: "ec2:RunInstances", Resource: "\($here):volume/*",
          Condition: { StringEquals: $ordered, NumericLessThanEquals: { "ec2:VolumeSize": $disk } }
        },
        {
          Effect: "Allow", Action: "ec2:RunInstances", Resource: "arn:aws:ec2:*::image/*",
          Condition: { StringEquals: { "ec2:Owner": [$canonical, "amazon"] } }
        },
        {
          Effect: "Allow", Action: "ec2:RunInstances",
          Resource: ["network-interface", "subnet", "security-group" | "\($here):\(.)/*"]
        },
        {
          Effect: "Allow", Action: "ec2:CreateTags", Resource: ["instance", "volume" | "\($here):\(.)/*"],
          Condition: { StringEquals: { "ec2:CreateAction": "RunInstances" } }
        },
        {
          Effect: "Allow", Action: "ec2:TerminateInstances", Resource: "\($here):instance/*",
          Condition: { StringEquals: { "aws:ResourceTag/hotbed": $tag } }
        }
      ]
    }' "${PLANS[@]}" in "${REGIONS[@]}"
}

for cmd in aws jq hotbed; do
  [[ ${1:-} == --print-policy && $cmd != jq ]] && continue
  command -v "$cmd" >/dev/null || die "required command not found: $cmd"
done

profile=() networks=() yes=
while [[ $# -gt 0 ]]; do
  case $1 in
    --print-policy)
      [[ $# -eq 3 ]] || die "--print-policy takes ACCOUNT_ID CLUSTER_ID"
      policy "$2" "$3"
      exit
      ;;
    --profile)
      profile=(--profile "${2:?--profile takes a name}")
      shift 2
      ;;
    --default-network)
      networks+=("${2:?--default-network takes a region}")
      shift 2
      ;;
    --yes)
      yes=1
      shift
      ;;
    *) die "unknown argument $1 (see the top of this file)" ;;
  esac
done
# ${x[@]+...}: macOS's bash 3.2 takes an empty array for an unset one.
as() { aws ${profile[@]+"${profile[@]}"} "$@"; }

account=$(as sts get-caller-identity --query Account --output text) || die "no AWS sign-in: aws sso login${profile[1]:+ --profile ${profile[1]}}"
cluster=$(hotbed nodes --json --jq .clusterId | tr -d '"')
[[ -n $cluster && $cluster != null ]] || die "hotbed nodes names no cluster"
user=hotbed-cloud-$cluster

echo "In AWS account $account, for the hotbed cluster $cluster, this will:"
echo "  - make (or update) the IAM user $user, which can order only"
echo "    ${PLANS[*]} in ${REGIONS[*]},"
echo "    and end only servers tagged hotbed=hotbed-$cluster"
echo "  - make it an access key, give that to the controller (hotbed cloud set-secret aws),"
echo "    and delete the user's older keys"
for region in ${networks[@]+"${networks[@]}"}; do
  echo "  - make the default network (VPC) of $region"
done
if [[ -z $yes ]]; then
  read -rp "Go on? [y/N] " answer
  [[ $answer == [yY]* ]] || die "nothing was changed"
fi

as iam get-user --user-name "$user" >/dev/null 2>&1 ||
  as iam create-user --user-name "$user" --tags "Key=hotbed,Value=hotbed-$cluster" >/dev/null
as iam put-user-policy --user-name "$user" --policy-name cloud-nodes --policy-document "$(policy "$account" "$cluster")"
for region in ${networks[@]+"${networks[@]}"}; do
  as ec2 create-default-vpc --region "$region" --query Vpc.VpcId --output text
done

old=$(as iam list-access-keys --user-name "$user" --query 'AccessKeyMetadata[].AccessKeyId' --output text)
[[ $(wc -w <<<"$old") -lt 2 ]] || die "$user has two access keys ($old), and may have no third: delete the one the controller does not use (aws iam list-access-keys, get-access-key-last-used)"
made=$(as iam create-access-key --user-name "$user" --output json)
id=$(jq -r .AccessKey.AccessKeyId <<<"$made")
# A key is known everywhere only some seconds after it is made. The
# controller checks it, a dry run of an order included, before it keeps it.
code=
for _ in 1 2 3 4 5 6 7 8; do
  sleep 8
  said=$(jq -r '.AccessKey | "AWS_ACCESS_KEY_ID=\(.AccessKeyId)\nAWS_SECRET_ACCESS_KEY=\(.SecretAccessKey)"' <<<"$made" |
    hotbed --json cloud set-secret aws --file - 2>&1) && code=OK && break
  code=$(jq -r '.error.code // empty' <<<"$said" 2>/dev/null) || code=
  # Only a key not known yet, or not yet allowed, is worth another try.
  [[ $code == NOT_AUTHORIZED ]] || break
done
case $code in
  OK) ;;
  NOT_AUTHORIZED | INVALID_ARGS | CONFLICT)
    # Refused, so not kept.
    as iam delete-access-key --user-name "$user" --access-key-id "$id"
    die "the controller refused the key, which is deleted again: $said"
    ;;
  *)
    # The controller may have kept it: deleting it could leave servers
    # with no key that can end them.
    die "whether the controller kept the access key $id is unknown, so it is left as it is: $said
See hotbed cloud secrets. If aws was not set just now, delete the key (aws iam delete-access-key --user-name $user --access-key-id $id) and run this again; if it was, delete the user's older ones: ${old:-none}"
    ;;
esac
for key in $old; do
  [[ $key == None ]] || as iam delete-access-key --user-name "$user" --access-key-id "$key"
done
echo "Done: hotbed cloud offers --provider aws"
