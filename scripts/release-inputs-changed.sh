#!/usr/bin/env bash
# Compare image build inputs, optionally checking whether later main commits
# restored the baseline tree.
set -euo pipefail

before=$1
after=$2
if [[ "$before" =~ ^0{40}$ ]]; then
  before=$(git hash-object -t tree /dev/null)
fi

inputs=('*.go' ':(exclude)*_test.go' go.mod go.sum Dockerfile .dockerignore)
later=
if [[ $# -eq 3 ]]; then
  # Only inspect main snapshots that touched image inputs since the tested commit.
  later=$(git rev-list --first-parent --ancestry-path "$after..$3" -- "${inputs[@]}")
fi
for revision in "$after" $later; do
  if git diff --quiet --no-ext-diff --no-renames "$before" "$revision" -- "${inputs[@]}"; then
    echo false
    exit 0
  else
    rc=$?
    [[ $rc -eq 1 ]] || exit "$rc"
  fi
done
echo true
