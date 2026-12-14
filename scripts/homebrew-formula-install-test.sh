#!/usr/bin/env bash
# Install the Homebrew formula from a local tap and run its test block.
#
# stable ARCHIVE   Install the prebuilt archive (the packaged release bytes)
#                  through the formula's non-HEAD path, then brew test.
# head             Build the formula --HEAD path from this checkout.
#
# Both modes install into the machine Homebrew prefix. The script refuses to
# run outside GitHub Actions unless MUXLIO_HOMEBREW_INSTALL_TEST=1, and it
# refuses to replace an existing muxlio formula or tap.
set -euo pipefail

export HOMEBREW_NO_AUTO_UPDATE=1
export HOMEBREW_NO_ENV_HINTS=1
export HOMEBREW_NO_INSTALL_CLEANUP=1
export HOMEBREW_NO_INSTALL_UPGRADE=1

repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
mode="${1:?Usage: scripts/homebrew-formula-install-test.sh stable ARCHIVE | head}"
archive="${2:-}"

if [[ -z "${GITHUB_ACTIONS:-}" && "${MUXLIO_HOMEBREW_INSTALL_TEST:-}" != 1 ]]; then
  echo "Refusing to install into Homebrew outside CI. Set MUXLIO_HOMEBREW_INSTALL_TEST=1 to run against this prefix." >&2
  exit 2
fi
command -v brew >/dev/null 2>&1 || { echo "brew is not installed" >&2; exit 2; }
if brew list --formula muxlio >/dev/null 2>&1; then
  echo "muxlio is already installed; refusing to replace it" >&2
  exit 2
fi
if brew tap | grep -qx 'muxlio/formula-test'; then
  echo "muxlio/formula-test is already tapped; refusing to replace it" >&2
  exit 2
fi

case "$mode" in
  stable)
    [[ -n "$archive" && -f "$archive" ]] || { echo "stable mode requires an archive path" >&2; exit 2; }
    ;;
  head)
    ;;
  *)
    echo "Unknown mode: $mode" >&2
    exit 2
    ;;
esac

work="$(mktemp -d)"
installed=0
tapped=0
cleanup() {
  status=$?
  if [[ "$installed" == 1 ]]; then
    brew uninstall --force muxlio >/dev/null 2>&1 || true
  fi
  if [[ "$tapped" == 1 ]]; then
    brew untap muxlio/formula-test >/dev/null 2>&1 || true
  fi
  if [[ -n "${head_branch:-}" ]]; then
    git -C "$repo" branch -D "$head_branch" >/dev/null 2>&1 || true
  fi
  rm -rf -- "$work"
  exit "$status"
}
trap cleanup EXIT

version="$(tr -d '[:space:]' < "$repo/VERSION")"
sha=""
file_url=""
if [[ "$mode" == stable ]]; then
  sha="$(shasum -a 256 "$archive" | awk '{print $1}')"
  file_url="$(node -e 'process.stdout.write(require("node:url").pathToFileURL(process.argv[1]).href)' "$archive")"
fi

head_url="https://github.com/Muxlio/muxlio.git"
head_specs='branch: "main"'
head_branch=""
if [[ "$mode" == head ]]; then
  head_branch="homebrew-formula-head-test-$$"
  git -C "$repo" branch -f "$head_branch" HEAD
  head_url="$repo"
  head_specs="using: :git, branch: \"${head_branch}\""
fi

node --input-type=module - "$repo/Formula/muxlio.rb" "$work/muxlio.rb" "$version" "$file_url" "$sha" "$head_url" "$head_specs" "$mode" <<'NODE'
import fs from 'node:fs';
const [sourcePath, dest, version, fileUrl, sha, headUrl, headSpecs, mode] = process.argv.slice(2);
const begin = '  # BEGIN MUXLIO STABLE RELEASE';
const end = '  # END MUXLIO STABLE RELEASE';
let source = fs.readFileSync(sourcePath, 'utf8');
const versionBegin = '  # BEGIN MUXLIO STABLE VERSION';
const versionEnd = '  # END MUXLIO STABLE VERSION';
const versionStart = source.indexOf(versionBegin);
const versionStop = source.indexOf(versionEnd);
if (versionStart < 0 || versionStop < 0) throw new Error('formula version markers missing');
let versionBlock = `${versionBegin}\n${versionEnd}`;
let stable = `${begin}\n${end}`;
if (mode === 'stable') {
  const pair = (inner, url, digest) => `    ${inner} do\n      url "${url}"\n      sha256 "${digest}"\n    end`;
  const osBlock = (outer, arm, intel) => `  ${outer} do\n${arm}\n${intel}\n  end`;
  versionBlock = `${versionBegin}\n  version "${version}"\n${versionEnd}`;
  stable = [
    begin,
    `  # Local install test of the packaged archive for ${version}.`,
    osBlock('on_macos', pair('on_arm', fileUrl, sha), pair('on_intel', fileUrl, sha)),
    osBlock('on_linux', pair('on_arm', fileUrl, sha), pair('on_intel', fileUrl, sha)),
    end,
  ].join('\n');
}
source = `${source.slice(0, versionStart)}${versionBlock}${source.slice(versionStop + versionEnd.length)}`;
const start = source.indexOf(begin);
const stop = source.indexOf(end);
if (start < 0 || stop < 0) throw new Error('formula markers missing');
source = `${source.slice(0, start)}${stable}${source.slice(stop + end.length)}`;
source = source.replace(
  'url "https://github.com/Muxlio/muxlio.git", branch: "main"',
  `url "${headUrl}", ${headSpecs}`,
);
fs.writeFileSync(dest, source);
NODE

tap="$work/tap"
mkdir -p "$tap/Formula"
cp "$work/muxlio.rb" "$tap/Formula/muxlio.rb"
git -C "$tap" init -q
git -C "$tap" add Formula/muxlio.rb
git -C "$tap" -c user.email="formula-test@example.invalid" -c user.name="Formula test" commit -qm "Formula install test"
brew tap muxlio/homebrew-formula-test "$tap"
tapped=1
brew trust muxlio/formula-test
brew audit muxlio/formula-test/muxlio

if [[ "$mode" == stable ]]; then
  brew install muxlio/formula-test/muxlio
else
  brew install --HEAD muxlio/formula-test/muxlio
fi
installed=1

opt_bin="$(brew --prefix)/bin/muxlio"
[[ -L "$opt_bin" ]] || { echo "Homebrew did not symlink muxlio into the prefix bin" >&2; exit 1; }
real="$(python3 -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$opt_bin")"
case "$real" in
  */Cellar/muxlio/*) ;;
  *) echo "Resolved muxlio binary is not inside the Homebrew Cellar: $real" >&2; exit 1 ;;
esac
keg="$(dirname "$(dirname "$real")")"
[[ -x "$keg/bin/muxlio" && -x "$keg/bin/muxlio-mcp" ]] || { echo "CLI or MCP binary is not executable in the keg" >&2; exit 1; }
[[ -x "$keg/libexec/muxlio/adapters/command" ]] || { echo "command adapter is not executable" >&2; exit 1; }
[[ -f "$keg/share/muxlio/ui/index.html" ]] || { echo "UI assets missing from the keg" >&2; exit 1; }
[[ -f "$keg/share/muxlio/compiler/register.mjs" ]] || { echo "bundled compiler missing from the keg" >&2; exit 1; }
if [[ "$mode" == stable ]]; then
  [[ ! -e "$keg/env" ]] || { echo "prebuilt install copied a build-machine env file into the keg" >&2; exit 1; }
elif [[ -f "$keg/env" ]] && ! grep -q "$keg" "$keg/env"; then
  echo "HEAD env file does not reference the Homebrew keg" >&2
  exit 1
fi
python3 -c 'import os,sys; mode=os.stat(sys.argv[1]).st_mode; raise SystemExit(0 if mode & 0o111 and mode & 0o002 == 0 else 1)' "$real" \
  || { echo "keg binary is not executable or is world-writable" >&2; exit 1; }

brew test muxlio/formula-test/muxlio
echo "Homebrew ${mode} install and formula test passed"
