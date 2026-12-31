#!/usr/bin/env bash
# Helpers for test/release/release-bump.venom.yml. Source this file; it sets
# up git isolation, builds scratch repositories and runs release-bump.sh.
set -euo pipefail

# Isolate git from the developer's configuration: a ~/.gitconfig with
# commit.gpgsign=true or an unusual identity must not reach the scratch repos.
export GIT_CONFIG_GLOBAL=/dev/null
export GIT_CONFIG_SYSTEM=/dev/null
export GIT_AUTHOR_NAME=vx-muro-test
export GIT_AUTHOR_EMAIL=vx-muro-test@invalid
export GIT_COMMITTER_NAME=vx-muro-test
export GIT_COMMITTER_EMAIL=vx-muro-test@invalid
# An inherited repository location (a git hook exports one) overrides git -C:
# the scratch commits and tags would go into that repository.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY
# Command-line config, which overrides the two files nulled above.
unset GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT

# Build a scratch repository that release-bump.sh can operate on: the real
# cliff.toml (so the asserted bump levels are the shipped ones, not a fixture
# that could drift) and one seed commit on main. It carries no tag and no
# VERSION file: vx-muro's version lives only in tags.
# Usage: init_release_repo <vx-muro-checkout> <work-dir>
# Sets: WORK_DIR (fresh directory under <work-dir>), REPO_DIR, RELEASE_BUMP.
init_release_repo() {
	local source_root="${1}" work_root="${2}"
	mkdir -p "${work_root}"
	WORK_DIR="$(mktemp -d -p "${work_root}")"
	REPO_DIR="${WORK_DIR}/project"
	RELEASE_BUMP="${source_root}/scripts/release-bump.sh"

	git init --initial-branch=main "${REPO_DIR}" >/dev/null 2>&1
	cp "${source_root}/cliff.toml" "${REPO_DIR}/cliff.toml"
	git -C "${REPO_DIR}" add cliff.toml
	git -C "${REPO_DIR}" commit -qm "chore: seed the scratch checkout"
}

# Commit a message against a unique file so every call changes the tree.
# Multi-line messages (a BREAKING CHANGE footer) pass through unchanged.
# Usage: commit_in <repo> <message>
commit_in() {
	local repo="${1}" message="${2}"
	local n
	n="$(git -C "${repo}" rev-list --count HEAD)"
	printf '%s\n' "${message}" >"${repo}/file-${n}"
	git -C "${repo}" add "file-${n}"
	git -C "${repo}" commit -qm "${message}"
}

# Run release-bump.sh against REPO_DIR, answering the prompt with <input>
# (empty is a bare Enter, which accepts the suggestion). stderr is folded
# into stdout so assertions see the prompt and diagnostics; the exit code is
# the script's.
# Usage: run_bump <input> [script-args...]
run_bump() {
	local input="${1}"
	shift
	printf '%s\n' "${input}" | ROOT_DIR="${REPO_DIR}" bash "${RELEASE_BUMP}" "$@" 2>&1
}
