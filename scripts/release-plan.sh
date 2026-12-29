#!/usr/bin/env bash
# Decide whether a tested main commit needs a new release and print its vX.Y.Z tag.
# Prints nothing (exit 0) when no unpublished code/image inputs changed.
set -euo pipefail

commit=$(git rev-parse --verify --end-of-options "$1^{commit}")
script_dir=$(cd "$(dirname "$0")" && pwd)
compare_inputs="$script_dir/release-inputs-changed.sh"

first_release_tag() {
  git tag --sort=-v:refname "$@" |
    awk '/^v[0-9]+\.[0-9]+\.[0-9]+$/ && !tag {tag=$0} END {print tag}'
}

semver_gt() {
  local a_maj a_min a_pat b_maj b_min b_pat
  IFS=. read -r a_maj a_min a_pat <<< "$1"
  IFS=. read -r b_maj b_min b_pat <<< "$2"
  if (( 10#$a_maj != 10#$b_maj )); then
    (( 10#$a_maj > 10#$b_maj ))
    return
  fi
  if (( 10#$a_min != 10#$b_min )); then
    (( 10#$a_min > 10#$b_min ))
    return
  fi
  (( 10#$a_pat > 10#$b_pat ))
}

# Sync latest tags and main from origin so queued runs see prior releases.
git fetch --tags origin refs/heads/main >&2
main=$(git rev-parse --verify 'FETCH_HEAD^{commit}')

# An existing tag on this commit allows idempotent re-runs of partially failed releases.
tag=$(first_release_tag --points-at "$commit")
if [[ -n "$tag" ]]; then
  printf '%s\n' "$tag"
  exit 0
fi

latest=$(first_release_tag)
baseline=0000000000000000000000000000000000000000
next_ver=0.1.0
if [[ -n "$latest" ]]; then
  baseline=$(git rev-parse --verify "refs/tags/$latest^{commit}")
  if git merge-base --is-ancestor "$commit" "$baseline"; then
    echo "Skipping superseded commit $commit; $latest already includes it." >&2
    exit 0
  fi
  if ! git merge-base --is-ancestor "$baseline" "$commit"; then
    echo "Cannot release $commit: it does not descend from $latest ($baseline)." >&2
    exit 1
  fi
  IFS=. read -r major minor patch <<< "${latest#v}"
  next_ver="${major}.${minor}.$((10#$patch + 1))"
fi

changed=$("$compare_inputs" "$baseline" "$commit")
if [[ "$changed" == false ]]; then
  echo "No unpublished image changes at $commit." >&2
  exit 0
fi

if ! git merge-base --is-ancestor "$commit" "$main"; then
  echo "Cannot release $commit: it is outside the current main history." >&2
  exit 1
fi
if [[ "$commit" != "$main" ]]; then
  changed=$("$compare_inputs" "$baseline" "$commit" "$main")
  if [[ "$changed" == false ]]; then
    echo "Skipping $commit: main has restored the released image inputs." >&2
    exit 0
  fi
fi

# Honor an explicit minor/major bump already committed in chart/Chart.yaml.
chart_ver=$(git show "$commit:chart/Chart.yaml" 2>/dev/null |
  awk '/^version:[[:space:]]*/ { gsub(/["'\'']/, "", $2); print $2; exit }')
if [[ "$chart_ver" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  if [[ -z "$latest" ]] || semver_gt "$chart_ver" "${latest#v}"; then
    if ! git rev-parse --verify --quiet "refs/tags/v${chart_ver}^{commit}" >/dev/null; then
      next_ver="$chart_ver"
    fi
  fi
fi

printf 'v%s\n' "$next_ver"
