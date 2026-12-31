#!/usr/bin/env bash
# Sourced by integration.sh, integration-k8s.sh and clean-all.sh: run a command
# under a host-wide exclusive lock, so runs from different checkouts or
# worktrees, which share container names, images, the compose project and the
# minikube profile, take turns instead of tearing each other's stack down.
#
# run_locked <name> <what> <command...>
#   Runs <command> while holding flock(1) on /tmp/vx-muro-<name>-<uid>.lock.
#   A fixed per-user path, so every shell of the user finds the same lock
#   whatever its environment ($VXM_INTEGRATION_LOCK_DIR replaces /tmp, for
#   tests only). A path that is a symlink, not a regular file or not the
#   user's is refused: /tmp is shared, and another user could create the name
#   first. While another run holds the lock, prints one line naming it (and
#   the pid it recorded) and waits up to $VXM_INTEGRATION_LOCK_TIMEOUT seconds
#   (default 7200); on timeout fails with exit 75 and says so. Signals keep
#   their defaults while waiting, so Ctrl-C abandons the wait and the command
#   never runs. Otherwise returns <command>'s exit code.
#   The calling shell holds the lock on fd 9 and records its pid in the lock
#   file. Once it holds the lock it ignores INT, TERM and HUP until the
#   command has exited: Ctrl-C signals the whole process group, and the
#   command (run with those signals at their defaults) may still be running
#   its exit trap, such as cycle's down, which must finish before a waiting
#   run starts. The command does not inherit fd 9, so a daemon a run leaves
#   behind (conmon) cannot hold the lock; the kernel drops it when the shell
#   exits, so every exit path, a crash included, releases it. The caller
#   should exit right after: its INT, TERM and HUP handling is restored, but
#   fd 9 is closed.
# Lock files are never removed: deleting a lock file another run is waiting on
# would split the lock.

run_locked() {
    local lock what=$2 timeout=${VXM_INTEGRATION_LOCK_TIMEOUT:-7200} rc=0
    lock=${VXM_INTEGRATION_LOCK_DIR:-/tmp}/vx-muro-$1-$(id -u).lock
    shift 2
    if [[ -L "$lock" ]] || { [[ -e "$lock" ]] && { [[ ! -f "$lock" ]] || [[ ! -O "$lock" ]]; }; }; then
        # shellcheck disable=SC2312 # id -un only names the owner in this message
        echo "refusing lock file $lock: it is a symlink, not a regular file or not owned by $(id -un); ask its owner (ls -l shows who) or root to remove it, or remove it yourself if it is yours and no run of yours is using it" >&2
        return 1
    fi
    exec 9>>"$lock"
    if ! flock -n 9; then
        echo "waiting up to ${timeout}s: another $what run or task clean:all (pid $(cat "$lock" 2>/dev/null || true)) holds $lock" >&2
        flock -w "$timeout" -E 75 9 || rc=$?
        if [[ "$rc" != 0 ]]; then
            [[ "$rc" != 75 ]] || echo "gave up after ${timeout}s waiting for another $what run or task clean:all to release $lock" >&2
            exec 9>&-
            return "$rc"
        fi
    fi
    echo "$$" >"$lock"
    trap '' INT TERM HUP
    env --default-signal=INT,TERM,HUP "$@" 9>&- || rc=$?
    trap - INT TERM HUP
    exec 9>&-
    return "$rc"
}
