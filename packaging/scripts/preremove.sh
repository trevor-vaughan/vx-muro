#!/bin/sh
# Package hook before removal: rpm %preun, deb prerm.
# rpm passes 0 on erase and 1 or more on upgrade. deb passes "remove" on
# removal, and "upgrade", "deconfigure" or "failed-upgrade" otherwise.
# Only a removal stops the service; an upgrade leaves it running, and so does
# a removal in favour of the other build (vx-muro-fips for vx-muro, or
# back), which ships the same unit and now owns the service. The stop
# drains within the unit's TimeoutStopSec; under command_ack: queued what is
# left stays in the spool, in the state directory, for the next start.
# A failing systemctl (a stop that times out, no bus) warns on stderr and
# never blocks the removal, as Debian's and Fedora's systemd helpers do.
set -e

case "$1" in
0 | remove) ;;
*) exit 0 ;;
esac

# deb: "remove in-favour <package> <version>" (the other build's Conflicts and
# Replaces). rpm (dnf swap) gives no such argument but installs the other
# build first: the unit then has a second owner while this one is erased.
if [ "${2:-}" = in-favour ]; then
    exit 0
fi
# The rpm -qf below runs inside rpm's own %preun. It relies on EL9+'s SQLite
# rpmdb, read-only, which takes no transaction lock, so it does not deadlock
# against the running erase; the EL9 and EL10 swap tests (suite 02) guard it.
# shellcheck disable=SC2312 # a failing rpm -qf yields 0 lines, which correctly means "not shared"
if [ "$1" = 0 ] && [ "$(rpm -qf /usr/lib/systemd/system/vx-muro.service 2>/dev/null | wc -l)" -gt 1 ]; then
    exit 0
fi

if [ -d /run/systemd/system ]; then
    systemctl disable --now vx-muro ||
        echo "vx-muro: warning: systemctl disable --now vx-muro failed; check 'systemctl status vx-muro' and stop it by hand" >&2
fi
