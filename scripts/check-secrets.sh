#!/usr/bin/env bash
# Scan exactly what Git is about to commit, including partially staged files.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

scanner="$(git rev-parse --path-format=absolute --git-common-dir)/tools/gitleaks"
if [[ ! -x "$scanner" ]]; then
  scanner=$(command -v gitleaks) || {
    echo 'Install Gitleaks 8.30.1 to run the local secret check. See CONTRIBUTING.md.' >&2
    exit 1
  }
fi

umask 077
tmp=$(mktemp -d)
trap 'rm -r "$tmp"' EXIT
snapshot="$tmp/index"
mkdir "$snapshot"
git checkout-index --all --prefix="$snapshot/"
# Apply the staged ignore rules, even when a private file was force-added.
blocked=$(git --work-tree="$snapshot" ls-files --cached --ignored --exclude-per-directory=.gitignore)
if [[ -n "$blocked" ]]; then
  printf 'Remove ignored files from the index before committing:\n%s\n' "$blocked" >&2
  exit 1
fi

# Print only the file, line and rule, never the matching line.
printf '%s\n' '{{range .}}{{.File}}:{{.StartLine}} ({{.RuleID}})
{{end}}' > "$tmp/format"
"$scanner" dir --config "$snapshot/.gitleaks.toml" --no-banner --redact=100 \
  --report-format template --report-template "$tmp/format" --report-path - --ignore-gitleaks-allow \
  --max-decode-depth 3 "$snapshot"
