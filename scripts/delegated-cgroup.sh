#!/usr/bin/env bash
# Sourced, not run: enter_delegated_cgroup, for scripts that start a rootless
# podman container with systemd as PID 1 from inside a container.

# enter_delegated_cgroup <name>: move the calling script into a cgroup its
# user owns. systemd needs a cgroup it may write, and a container's cgroup is
# not delegated to its user (a normal host's systemd user session does that).
# So make /sys/fs/cgroup/<name> (with sudo, if missing), hand it over, and
# move the script into a leaf of it: podman then creates its containers'
# cgroups beside that leaf. The move needs sudo on every run: it writes the
# common ancestor's side of the move, which stays root's.
enter_delegated_cgroup() {
    local cgroup=/sys/fs/cgroup/$1 uid gid
    if [[ ! -d "$cgroup/launch" ]]; then
        sudo -n mkdir -p "$cgroup" ||
            { echo "systemd in a nested container needs passwordless sudo to create $cgroup" >&2; exit 1; }
        uid=$(id -u)
        gid=$(id -g)
        sudo -n chown "$uid:$gid" "$cgroup" "$cgroup/cgroup.procs" \
            "$cgroup/cgroup.subtree_control" "$cgroup/cgroup.threads"
        sed 's/\([^ ]\+\)/+\1/g' "$cgroup/cgroup.controllers" >"$cgroup/cgroup.subtree_control"
        mkdir "$cgroup/launch"
    fi
    echo "$$" | sudo -n tee "$cgroup/launch/cgroup.procs" >/dev/null ||
        { echo "cannot move this script into $cgroup/launch (needs passwordless sudo)" >&2; exit 1; }
}
