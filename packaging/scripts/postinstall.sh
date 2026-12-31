#!/bin/sh
# Package hook after install or upgrade: rpm %post, deb postinst.
# rpm passes the number of installed versions: 1 on install, 2 or more on
# upgrade. deb passes "configure" and the previously configured version
# (empty on a first install). Never enables, starts or restarts the service:
# a fresh install has no certificate yet, and after an upgrade the operator
# restarts when a store-schema or spool-format change is acceptable. An
# install can also replace the other build (vx-muro-fips for vx-muro, or
# back) while the service runs; that is told like an upgrade.
# A failing systemctl warns on stderr and never fails the package
# transaction, as Debian's and Fedora's systemd helpers do.
set -e

case "$1" in
1) action=install ;;
[0-9]*) action=upgrade ;;
configure)
    # Also given a version when reinstalling after a remove without purge.
    if [ -z "${2:-}" ]; then action=install; else action=upgrade; fi ;;
*)
    # deb abort-upgrade, abort-remove, abort-deconfigure: a failed upgrade or
    # removal is being rolled back. Nothing here changed state to undo.
    exit 0 ;;
esac

# What to tell the operator: the next steps for a service never set up or
# since removed (neither enabled nor running); a note when the service still
# runs the binary this package replaced. Without systemd running (a
# container, a chroot) an install gives the next steps and an upgrade says
# nothing.
message=$action
if [ -d /run/systemd/system ]; then
    systemctl daemon-reload ||
        echo "vx-muro: warning: systemctl daemon-reload failed; run it before starting vx-muro" >&2
    if systemctl is-active --quiet vx-muro; then
        message=running
    elif ! systemctl is-enabled --quiet vx-muro; then
        message=install
    else
        message=upgrade
    fi
fi

case "$message" in
install)
    cat <<'MSG'
vx-muro is installed; the service is neither enabled nor started. To set it
up, as root (docs/user/install.md under /usr/share/doc/vx-muro*):
  1. vx-muro preflight /etc/puppetlabs/code
  2. vx-muro setup --write-config /etc/vx-muro/vx-muro.yaml
     (the CA signs only with "allow-subject-alt-names: true" in its ca.conf;
     restart puppetserver after changing it.
     Once the certificate is signed, set allow-subject-alt-names back to
     false and restart puppetserver again.)
  3. apply the Puppet settings setup prints, then restart the Puppet server
  4. systemctl enable --now vx-muro
MSG
    ;;
running)
    cat <<'MSG'
vx-muro was upgraded or replaced; the running service was not restarted and
still runs the previous binary. Compare "vx-muro --version" with the
vx_muro_build_info metric and read the release notes for a store-schema or
spool-format change, then run "systemctl restart vx-muro" when that cost is
acceptable.
MSG
    ;;
*) ;;
esac
