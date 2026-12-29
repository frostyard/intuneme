#!/bin/sh
# Select an optional GoReleaser release-notes argument for a stable tag.
#
# Usage: scripts/release-notes.sh MANIFEST STREAM TAG SHA OUT_DIR
#
# Prints a bare argument such as "--release-notes=/tmp/curated.md" when a
# stable tag has a previous reachable stable tag and a non-empty valid render.
# The workflow inserts the separating space only when this output is present.
# Renderer stdout is redirected to stderr, so stdout holds only that argument.
# Prints nothing (exit 0) for an
# unsupported tag, a missing previous tag, an empty render or any render error,
# so the caller keeps the existing generated-notes path. It never creates a
# tag, pushes, publishes or reads credentials.
set -eu

manifest=${1:-.github/changelog.json}
stream=${2:-stable}
tag=${3:-}
sha=${4:-}
out_dir=${5:-}

if [ -z "$tag" ] || [ -z "$sha" ] || [ -z "$out_dir" ]; then
  exit 0
fi
printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$' || exit 0

target=$(git rev-parse --verify "${sha}^{commit}" 2>/dev/null || true)
[ -n "$target" ] || exit 0
parent=$(git rev-parse --verify "${target}^" 2>/dev/null || true)
[ -n "$parent" ] || exit 0

# Choose the highest exact stable tag reachable from the target's parent.
# git describe would stop at an intervening prerelease, and an unrelated
# newer tag is not reachable, so neither can displace the previous release.
previous=""
while IFS= read -r candidate; do
  [ -n "$candidate" ] || continue
  printf '%s\n' "$candidate" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$' || continue
  previous=$candidate
  break
done <<EOF
$(git tag --merged "$parent" --list 'v*' --sort=-v:refname 2>/dev/null || true)
EOF
[ -n "$previous" ] || exit 0

# The heading date comes from the target object, not the runner clock:
# an annotated tag's tagger date, otherwise the target commit's committer
# date, normalized to UTC. A rerun of the same target renders the same date.
if [ "$(git cat-file -t "refs/tags/$tag" 2>/dev/null || true)" = "tag" ]; then
  target_date=$(git for-each-ref --format='%(taggerdate:iso-strict)' "refs/tags/$tag" 2>/dev/null || true)
else
  target_date=$(git show -s --format=%cI "$target" 2>/dev/null || true)
fi
[ -n "$target_date" ] || exit 0
release_date=$(date -u -d "$target_date" +%F 2>/dev/null || true)
[ -n "$release_date" ] || exit 0

notes="$out_dir/curated-release-notes.md"
manifest_out="$out_dir/curated-release-notes.json"
if ! mkdir -p "$out_dir"; then
  echo "release-notes: output directory unavailable; generated notes remain" >&2
  exit 0
fi
if ! command -v node >/dev/null 2>&1; then
  echo "release-notes: node is unavailable; generated notes remain" >&2
  exit 0
fi
# A previous run's files must never stand in for this render, and renderer
# stdout is diagnostics: keep it off selector stdout, which carries only the
# optional argument.
if ! rm -f "$notes" "$manifest_out"; then
  echo "release-notes: could not clear previous notes; generated notes remain" >&2
  exit 0
fi
if node scripts/changelog.mjs render \
  --manifest "$manifest" \
  --stream "$stream" \
  --base "$previous" \
  --end "$target" \
  --version "${tag#v}" \
  --date "$release_date" \
  --output "$notes" \
  --manifest-output "$manifest_out" >&2; then
  if [ -s "$notes" ]; then
    printf '%s\n' "--release-notes=$notes"
  fi
else
  rm -f "$notes" "$manifest_out" 2>/dev/null || true
  echo "release-notes: rendered notes were not used; generated notes remain" >&2
fi
