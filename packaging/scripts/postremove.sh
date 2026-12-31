#!/bin/sh
# Package hook after removal: rpm %postun, deb postrm.
# rpm passes 0 on erase and 1 or more on upgrade. deb passes "remove",
# "purge", "upgrade", "failed-upgrade", "abort-install", "abort-upgrade" or
# "disappear". Removal keeps the configuration and the store. Only deb purge
# deletes them: /etc/vx-muro and the state directory, /var/lib/private/vx-muro
# with its /var/lib/vx-muro link (the store and the command spool). RPM has
# no purge; install.md says how to delete them by hand. Purging a package
# that was replaced by the other build (vx-muro-fips for vx-muro, or back)
# keeps them: the build that now ships the unit uses them. A failing
# systemctl warns on stderr and never fails the package transaction.
set -e

case "$1" in
0 | remove)
    if [ -d /run/systemd/system ]; then
        systemctl daemon-reload ||
            echo "vx-muro: warning: systemctl daemon-reload failed" >&2
    fi ;;
purge)
    owner=$(dpkg-query -S /usr/lib/systemd/system/vx-muro.service 2>/dev/null | cut -d: -f1)
    if [ -n "$owner" ]; then
        echo "vx-muro: $owner ships the vx-muro service now; /etc/vx-muro and the store are kept" >&2
    else
        rm -rf /etc/vx-muro /var/lib/private/vx-muro /var/lib/vx-muro
    fi ;;
*) ;;
esac
