#!/usr/bin/env bash
# Verifies all CLIs are installed and AWS credentials work.
set -uo pipefail
ok=1
for t in aws eksctl kubectl docker helm git; do
  if command -v "$t" >/dev/null; then echo "OK   $t"; else echo "MISSING $t"; ok=0; fi
done
aws sts get-caller-identity >/dev/null 2>&1 && echo "OK   AWS credentials" || { echo "FAIL AWS credentials (run: aws configure)"; ok=0; }
docker info >/dev/null 2>&1 && echo "OK   Docker daemon running" || { echo "FAIL Docker daemon not running"; ok=0; }
[ "$ok" = 1 ] && echo "All good." || { echo "Fix the items above first."; exit 1; }
