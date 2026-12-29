#!/usr/bin/env bash
# Update chart/Chart.yaml version and appVersion on origin/main after the release
# container image has been published, so ArgoCD syncs the new version cleanly.
set -euo pipefail

version=${1#v}
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Invalid release version: $1" >&2
  exit 1
fi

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

tmp=""
trap 'rm -f "${tmp:-}"' EXIT

max_attempts=3
for attempt in $(seq 1 "$max_attempts"); do
  git fetch --no-tags origin refs/heads/main >&2
  git checkout --detach FETCH_HEAD >&2

  current_ver=$(awk '/^version:[[:space:]]*/ { gsub(/["'\'']/, "", $2); print $2; exit }' chart/Chart.yaml)
  current_app=$(awk '/^appVersion:[[:space:]]*/ { gsub(/["'\'']/, "", $2); print $2; exit }' chart/Chart.yaml)

  if [[ "$current_ver" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] && semver_gt "$current_ver" "$version"; then
    echo "Skipping chart bump: chart/Chart.yaml is already at $current_ver (> $version)." >&2
    exit 0
  fi
  if [[ "$current_ver" == "$version" && "$current_app" == "$version" ]]; then
    echo "chart/Chart.yaml is already at $version." >&2
    exit 0
  fi

  tmp=$(mktemp)
  awk -v ver="$version" '
    /^version:[[:space:]]*/ { print "version: " ver; v_done=1; next }
    /^appVersion:[[:space:]]*/ { print "appVersion: \"" ver "\""; a_done=1; next }
    { print }
    END { if (!v_done || !a_done) exit 1 }
  ' chart/Chart.yaml > "$tmp"
  mv "$tmp" chart/Chart.yaml

  helm lint --strict chart \
    --set solix.existingSecret=solarbank-bot \
    --set mqtt.host=mosquitto.default.svc.cluster.local >&2
  rendered=$(helm template solarbank-bot chart \
    --set solix.existingSecret=solarbank-bot \
    --set mqtt.host=mosquitto.default.svc.cluster.local)
  if ! grep -Fq "ghcr.io/0bu/solarbank-bot:${version}" <<<"$rendered"; then
    echo "Rendered chart does not reference ghcr.io/0bu/solarbank-bot:${version}" >&2
    exit 1
  fi

  git -c user.name="github-actions[bot]" \
      -c user.email="41898282+github-actions[bot]@users.noreply.github.com" \
      -c commit.gpgsign=false \
      commit -m "chore(release): bump chart and appVersion to ${version}" -- chart/Chart.yaml >&2

  if git push origin HEAD:refs/heads/main >&2; then
    echo "Updated chart/Chart.yaml on main to ${version}." >&2
    exit 0
  fi

  echo "Push attempt ${attempt}/${max_attempts} failed (non-fast-forward?); retrying..." >&2
done

echo "Failed to push chart bump for ${version} after ${max_attempts} attempts." >&2
exit 1
