#!/usr/bin/env bash
# Usage: clean-all.sh <task> (task clean:all; <task> is the task executable)
# Runs task clean, then removes .tools/ and the images the integration tasks
# build, each by its name: never a prune, never --force. Succeeds if there is
# no podman or an image is not there; fails, after trying them all, if podman
# will not remove one (a container uses it).
# Integration and cluster runs use what it removes, task clean's files included,
# so it first takes their host-wide locks (scripts/integration-lock.sh), always
# integration and then k8s, and cleans and removes nothing until it holds them.
set -euo pipefail
task_exe=${1:?usage: clean-all.sh <task>}
root=$(cd "$(dirname "$0")/.." && pwd)

if [[ "${VXM_CLEAN_LOCKED:-}" != 1 ]]; then
    lock_sh=$root/scripts/integration-lock.sh
    # shellcheck source=scripts/integration-lock.sh
    . "$lock_sh"
    export VXM_CLEAN_LOCKED=1
    # run_locked is a shell function: the second lock is taken by a shell of its own.
    # shellcheck disable=SC2016 # that shell expands $1, $2 and $3
    run_locked integration integration bash -euo pipefail -c \
        '. "$1"; run_locked k8s "integration:k8s" bash "$2" "$3"' bash "$lock_sh" "$root/scripts/clean-all.sh" "$task_exe"
    exit
fi

"$task_exe" --dir "$root" clean
# <task> may be relative to the directory the user ran it from, which clean may
# have removed: nothing after this needs it.
cd "$root"

# A symlinked .tools loses the link, not its target. Go module files are in
# read-only directories, which rm cannot empty; find does not follow links.
tools=$root/.tools
if [[ -d "$tools" ]] && [[ ! -L "$tools" ]]; then
    find "$tools" -type d ! -perm -u+w -exec chmod u+w {} +
fi
rm -rf -- "$tools"

if ! command -v podman >/dev/null; then
    echo "podman not found: no images to remove"
    exit 0
fi
# shellcheck source=scripts/integration-images.sh
. "$root/scripts/integration-images.sh"
rc=0
for image in "${integration_images[@]}"; do
    podman rmi --ignore "$image" || { echo "could not remove $image" >&2; rc=1; }
done
exit "$rc"
