#!/usr/bin/env bash
# Open or update a pull request for a prepared Homebrew formula diff.
#
# The destination is only refs/heads/homebrew-formula/v<stable-version>.
# The protected default branch is never pushed. Authentication is
# HOMEBREW_FORMULA_TOKEN (a fine-grained token or GitHub App token). The
# workflow GITHUB_TOKEN is not used: commits created with it do not trigger
# the pull_request checks branch protection requires.
set -euo pipefail

version="${1:?Usage: scripts/homebrew-formula-pr.sh <version>}"
repo_slug="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
default_branch="${DEFAULT_BRANCH:?DEFAULT_BRANCH is required}"
token="${HOMEBREW_FORMULA_TOKEN:-}"

if [[ ! "$version" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
  echo "Refusing to derive a branch from version: $version" >&2
  exit 1
fi
branch="homebrew-formula/v${version}"
dest="refs/heads/${branch}"
if [[ "$dest" == "refs/heads/${default_branch}" || "$dest" == "refs/heads/main" || "$dest" == "refs/heads/master" ]]; then
  echo "Refusing to push the protected default branch" >&2
  exit 1
fi
case "$branch" in
  homebrew-formula/v*) ;;
  *) echo "Refusing unexpected formula branch: $branch" >&2; exit 1 ;;
esac
if [[ -z "$token" ]]; then
  echo "HOMEBREW_FORMULA_TOKEN is not configured." >&2
  echo "This job does not push with GITHUB_TOKEN, because that token cannot trigger required pull_request checks and must not bypass branch protection." >&2
  echo "Create a fine-grained token or GitHub App token with contents and pull-request write on ${repo_slug} only, store it as HOMEBREW_FORMULA_TOKEN, and rerun this job. The formula patch artifact can be reviewed in the meantime." >&2
  exit 1
fi
if git diff --quiet -- Formula/muxlio.rb && git diff --cached --quiet -- Formula/muxlio.rb; then
  echo "No formula diff to propose" >&2
  exit 0
fi

git add -- Formula/muxlio.rb
git -c user.name="Muxlio formula update" -c user.email="41898282+github-actions[bot]@users.noreply.github.com" \
  commit -m "Update Homebrew formula to ${version}."

askpass="$(mktemp)"
trap 'rm -f "$askpass"' EXIT
cat > "$askpass" <<'EOF'
#!/bin/sh
case "$1" in
  *Username*) printf '%s\n' 'x-access-token' ;;
  *) printf '%s\n' "$HOMEBREW_FORMULA_TOKEN" ;;
esac
EOF
chmod 700 "$askpass"

git_with_formula_token() {
  GIT_ASKPASS="$askpass" GIT_TERMINAL_PROMPT=0 \
    git -c credential.helper= "$@"
}
remote_url="https://github.com/${repo_slug}.git"
if git_with_formula_token ls-remote --exit-code --heads origin "$branch" >/dev/null; then
  git_with_formula_token fetch --no-tags origin "$branch"
  remote_formula="$(mktemp)"
  if git show "origin/${branch}:Formula/muxlio.rb" > "$remote_formula" 2>/dev/null && cmp -s Formula/muxlio.rb "$remote_formula"; then
    rm -f "$remote_formula"
    echo "Formula branch ${branch} already contains this release"
  else
    rm -f "$remote_formula"
    git_with_formula_token push --force-with-lease="refs/heads/${branch}:refs/remotes/origin/${branch}" \
      "$remote_url" "HEAD:${dest}"
  fi
else
  status=$?
  if [[ "$status" -ne 2 ]]; then
    exit "$status"
  fi
  git_with_formula_token push "$remote_url" "HEAD:${dest}"
fi

export GH_TOKEN="$token"
title="Update Homebrew formula to ${version}"
body_file="$(mktemp)"
cat > "$body_file" <<EOF
## Summary

Updates \`Formula/muxlio.rb\` to the already-published stable release \`v${version}\`.

The stable install uses the tested prebuilt archives and their published SHA-256 checksums from \`release-manifest.json\`. It does not compile those archives. \`brew install --HEAD\` still builds main from source.

This pull request is the only proposed change to the protected branch. Branch protection stays in force; merging still requires the repository's checks.

## Test plan

- [ ] Confirm the formula version is not older than the version already on the base branch
- [ ] \`brew audit\` / \`brew style\` on the formula
- [ ] \`brew install Muxlio/muxlio/muxlio\` and \`brew test Muxlio/muxlio/muxlio\` on a supported runner
- [ ] \`brew install --HEAD Muxlio/muxlio/muxlio\` still builds from source
EOF
existing="$(gh pr list --repo "$repo_slug" --head "$branch" --base "$default_branch" --json number --jq '.[0].number')"
if [[ -n "$existing" && "$existing" != "null" ]]; then
  gh pr edit "$existing" --repo "$repo_slug" --title "$title" --body-file "$body_file"
  echo "Updated pull request #${existing}"
else
  gh pr create --repo "$repo_slug" --base "$default_branch" --head "$branch" --title "$title" --body-file "$body_file"
fi
rm -f "$body_file"
