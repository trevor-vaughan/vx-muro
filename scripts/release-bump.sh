#!/usr/bin/env bash
# release-bump.sh — bump the release version, regenerate CHANGELOG.md, commit
# and tag. Driven by `task release:bump`.
#
# vx-muro keeps its version only in git tags: the current version is the
# latest reachable v* tag, or 0.0.0 when there is none. The new version comes
# from the first argument, or from an interactive prompt whose default is what
# git-cliff derives from the Conventional Commits since that tag. cliff.toml's
# [bump] block defines the levels: while the major version is 0, a breaking
# change bumps the minor and a feature bumps the patch, so nothing here ever
# auto-suggests 1.0.0.
#
# The release commit contains CHANGELOG.md only. Nothing is pushed: the commit
# and the annotated tag stay local until the operator publishes them.
#
# Env:
#   ROOT_DIR   repository to operate on (default: this checkout)
#   GIT_CLIFF  git-cliff executable (default: .tools/bin/git-cliff of this
#              checkout when present, else git-cliff on PATH)
set -euo pipefail

SCRIPT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ROOT_DIR="${ROOT_DIR:-${SCRIPT_ROOT}}"
if [[ -z "${GIT_CLIFF:-}" ]]; then
	if [[ -x "${SCRIPT_ROOT}/.tools/bin/git-cliff" ]]; then
		GIT_CLIFF="${SCRIPT_ROOT}/.tools/bin/git-cliff"
	else
		GIT_CLIFF=git-cliff
	fi
fi
SEMVER_RE='^[0-9]+\.[0-9]+\.[0-9]+$'

die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}

# Echo <version> with its patch component incremented. This is the suggestion
# whenever git-cliff cannot infer a bump: it echoes the current tag back when
# nothing releasable follows it.
patch_bump() {
	local major minor patch
	IFS=. read -r major minor patch <<<"${1}"
	printf '%s.%s.%s\n' "${major}" "${minor}" "$((patch + 1))"
}

# True when <candidate> sorts strictly after <current> under version ordering.
is_greater() {
	local current="${1}" candidate="${2}" sorted
	[[ "${current}" != "${candidate}" ]] || return 1
	sorted="$(printf '%s\n%s\n' "${current}" "${candidate}" | sort -V)"
	[[ "${sorted%%$'\n'*}" == "${current}" ]]
}

if ! command -v "${GIT_CLIFF}" >/dev/null 2>&1; then
	die "git-cliff not found (looked for '${GIT_CLIFF}'). Install the pinned version with: task tools"
fi

[[ -f "${ROOT_DIR}/cliff.toml" ]] || die "no cliff.toml in ${ROOT_DIR}"

if ! git -C "${ROOT_DIR}" diff --quiet || ! git -C "${ROOT_DIR}" diff --cached --quiet; then
	die "working tree has uncommitted changes; commit or stash them first"
fi

# --abbrev=0 yields the nearest reachable tag rather than a describe string.
# The match pattern keeps non-release tags out of the answer; cliff.toml's
# tag_pattern does the same for git-cliff.
last_tag="$(git -C "${ROOT_DIR}" describe --tags --match 'v[0-9]*' --abbrev=0 2>/dev/null || true)"
current="${last_tag#v}"
if [[ -z "${last_tag}" ]]; then
	current=0.0.0
	printf 'note: no v* release tag found; the current version is %s\n' "${current}" >&2
fi
[[ "${current}" =~ ${SEMVER_RE} ]] || die "latest release tag ${last_tag} is not vMAJOR.MINOR.PATCH"

suggested="$("${GIT_CLIFF}" --config "${ROOT_DIR}/cliff.toml" --repository "${ROOT_DIR}" --bumped-version)" ||
	die "git-cliff --bumped-version failed (its own error is above)"
suggested="${suggested#v}"
[[ "${suggested}" =~ ${SEMVER_RE} ]] || die "git-cliff returned an unusable version ('${suggested}')"
# With nothing releasable since the tag, git-cliff echoes the tag back.
# shellcheck disable=SC2310  # is_greater is a predicate — its return value is the answer, so set -e suppression is intentional
if ! is_greater "${current}" "${suggested}"; then
	printf 'note: no releasable commits since %s; suggesting a patch bump\n' "${last_tag:-the start of history}" >&2
	suggested="$(patch_bump "${current}")"
fi

new="${1:-}"
if [[ -z "${new}" ]]; then
	printf 'Current version: %s\n' "${current}" >&2
	printf 'New version [%s]: ' "${suggested}" >&2
	# read fails on EOF, which is how a closed stdin reaches us. Failing here
	# beats defaulting silently: a scripted caller that meant to pass a version
	# would otherwise cut a release nobody chose.
	IFS= read -r reply ||
		die "no version given and stdin is closed; pass one as an argument (task release:bump -- ${suggested})"
	new="${reply:-${suggested}}"
fi

[[ "${new}" =~ ${SEMVER_RE} ]] || die "'${new}' is not a semantic version (expected MAJOR.MINOR.PATCH)"
# shellcheck disable=SC2310  # is_greater is a predicate — its return value is the answer, so set -e suppression is intentional
is_greater "${current}" "${new}" || die "${new} is not greater than the current version ${current}"
if git -C "${ROOT_DIR}" rev-parse -q --verify "refs/tags/v${new}" >/dev/null 2>&1; then
	die "tag v${new} already exists"
fi

# Regenerate the whole file rather than prepending. The release commit written
# below is skipped by cliff.toml's commit_parsers, so a later full regeneration
# reproduces this same content — a prepend would drift the moment history is
# rewritten or the config changes.
"${GIT_CLIFF}" \
	--config "${ROOT_DIR}/cliff.toml" \
	--repository "${ROOT_DIR}" \
	--tag "v${new}" \
	--output "${ROOT_DIR}/CHANGELOG.md"

git -C "${ROOT_DIR}" add CHANGELOG.md
# A run whose tag failed (signing, say) left the release commit behind; a
# repeat finds nothing new to commit and only tags it.
head_subject="$(git -C "${ROOT_DIR}" log -1 --format=%s)"
if ! git -C "${ROOT_DIR}" diff --cached --quiet || [[ "${head_subject}" != "chore(release): v${new}" ]]; then
	git -C "${ROOT_DIR}" commit -qm "chore(release): v${new}"
fi
git -C "${ROOT_DIR}" tag -a "v${new}" -m "v${new}"

printf '✅ Released v%s — the commit and tag are local only; publish them yourself when ready\n' "${new}"
