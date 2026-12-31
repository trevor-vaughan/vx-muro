#!/bin/sh
# Usage: pkgtool.sh <rpm|deb> <command> [argument]
# Runs inside a package test container (test/artifact/suites/02-packages.venom.yml
# and 05-systemd.venom.yml), so one Venom step states the same test for EL and
# Debian. POSIX sh: Debian's /bin/sh is dash. Commands:
#   install FILE     dnf install / apt-get install (dependencies from the distro)
#   reinstall FILE   dnf reinstall / dpkg -i of the same version again
#   remove PKG       dnf remove / apt-get remove
#   swap OLD FILE    replaces installed package OLD with the conflicting package
#                    FILE: dnf swap / dpkg -i (dpkg removes OLD "in favour" of
#                    FILE; apt-get install would remove OLD first, plainly)
#   purge PKG        apt-get purge (deb only)
#   has PKG          prints "installed" or "absent"
#   files PKG        the package's regular files, sorted
#   meta FILE        name=, arch= (Go names), depends=, conflicts=, replaces= of a
#                    package file (rpm: its Obsoletes, which nfpm makes of replaces)
#   seed             writes a config and a store as setup and systemd would
#   state            prints present/absent for the config, store and state link
#   serve-setup DIR  installs pki.sh's output from DIR where the unit reads it
#                    (Puppet's ssldir 0771, vx-muro/ 0700 root, the key 0600
#                    root) and writes /etc/vx-muro/vx-muro.yaml 0600 for it
#                    (CRL reloaded every 2 s)
#   service          on a running systemd, facts about the vx-muro service's
#                    main process: pid=, uid=, the command line, its sandbox
#                    (no_new_privs, seccomp mode, effective capabilities, user
#                    namespace) and whether its UID can read the key at its
#                    path and as the credential, and the store's mode and owner
#   fake-systemd     makes systemd look running: /run/systemd/system exists and
#                    systemctl only logs its arguments to /run/vxmtest/systemctl.log;
#                    is-active succeeds while /run/vxmtest/active exists,
#                    is-enabled while /run/vxmtest/enabled does, and a
#                    successful "disable --now" removes both; every other
#                    call fails (exit 1) while /run/vxmtest/fail exists
#   calls            prints and clears the systemctl log, as two lines: the
#                    distinct calls naming vx-muro ("vx-muro: a,b"), then
#                    the others ("other: c,d")
set -eu
kind=${1:?kind (rpm or deb) required}
cmd=${2:?command required}
arg=${3:-}
export DEBIAN_FRONTEND=noninteractive

case "$kind:$cmd" in
rpm:install) dnf install -y "$arg" ;;
deb:install) apt-get update -qq && apt-get install -y "$arg" ;;
rpm:reinstall) dnf reinstall -y "$arg" ;;
deb:reinstall) dpkg -i "$arg" ;;
rpm:remove) dnf remove -y "$arg" ;;
deb:remove) apt-get remove -y "$arg" ;;
rpm:swap) dnf swap -y "$arg" "${4:?package file required}" ;;
deb:swap) dpkg -i "${4:?package file required}" ;;
deb:purge) apt-get purge -y "$arg" ;;
rpm:has)
    if rpm -q "$arg" >/dev/null 2>&1; then echo installed; else echo absent; fi ;;
deb:has)
    # shellcheck disable=SC2312 # a failing dpkg-query means the package is not installed, which prints absent
    if [ "$(dpkg-query -W -f '${db:Status-Status}' "$arg" 2>/dev/null)" = installed ]; then
        echo installed
    else
        echo absent
    fi ;;
rpm:files | deb:files)
    if [ "$kind" = rpm ]; then rpm -ql "$arg"; else dpkg -L "$arg"; fi |
        while IFS= read -r f; do
            if [ -f "$f" ] && [ ! -L "$f" ]; then echo "$f"; fi
        done | LC_ALL=C sort ;;
rpm:meta)
    rpm -qp --qf 'name=%{NAME}\narch=%{ARCH}\n' "$arg" | sed 's/^arch=x86_64$/arch=amd64/; s/^arch=aarch64$/arch=arm64/'
    # shellcheck disable=SC2312 # a failing rpm query prints an empty value, which the suite's expected metadata rejects
    echo "depends=$(rpm -qp --requires "$arg" | grep -v '^rpmlib(' | LC_ALL=C sort | paste -sd, -)"
    # shellcheck disable=SC2312 # as above
    echo "conflicts=$(rpm -qp --conflicts "$arg" | LC_ALL=C sort | paste -sd, -)"
    # shellcheck disable=SC2312 # as above
    echo "replaces=$(rpm -qp --obsoletes "$arg" | LC_ALL=C sort | paste -sd, -)" ;;
deb:meta)
    # shellcheck disable=SC2312 # a failing dpkg-deb prints an empty value, which the suite's expected metadata rejects
    echo "name=$(dpkg-deb -f "$arg" Package)"
    # shellcheck disable=SC2312 # as above
    echo "arch=$(dpkg-deb -f "$arg" Architecture)"
    # shellcheck disable=SC2312 # as above
    echo "depends=$(dpkg-deb -f "$arg" Depends)"
    # shellcheck disable=SC2312 # as above
    echo "conflicts=$(dpkg-deb -f "$arg" Conflicts)"
    # shellcheck disable=SC2312 # as above
    echo "replaces=$(dpkg-deb -f "$arg" Replaces)" ;;
*:seed)
    mkdir -p /var/lib/private/vx-muro
    chmod 0700 /var/lib/private /var/lib/private/vx-muro
    echo store >/var/lib/private/vx-muro/vx-muro.db
    ln -sfn private/vx-muro /var/lib/vx-muro
    (umask 077 && echo "site: puppet.example.test" >/etc/vx-muro/vx-muro.yaml) ;;
*:state)
    for p in /etc/vx-muro /etc/vx-muro/vx-muro.yaml /var/lib/private/vx-muro/vx-muro.db /var/lib/vx-muro; do
        if [ -e "$p" ] || [ -L "$p" ]; then echo "$p present"; else echo "$p absent"; fi
    done ;;
*:serve-setup)
    ssl=/etc/puppetlabs/puppet/ssl
    install -d -m 0771 "$ssl"
    install -d -m 0755 "$ssl/certs"
    install -d -m 0700 "$ssl/vx-muro"
    install -m 0644 "$arg/ca.pem" "$ssl/certs/ca.pem"
    install -m 0644 "$arg/crl.pem" "$ssl/crl.pem"
    install -m 0644 "$arg/server.pem" "$ssl/vx-muro/vx-muro.pem"
    install -m 0600 "$arg/server.key" "$ssl/vx-muro/vx-muro.key"
    mkdir -p /etc/vx-muro
    (umask 077 && printf '%s\n' "site: vx-muro.test" "trust_bundle: $ssl/certs/ca.pem" "crl_source: $ssl/crl.pem" \
        "crl_refresh_interval: 2s" "identity_map:" "  compiler: compiler" "  reader: reader" >/etc/vx-muro/vx-muro.yaml) ;;
*:service)
    pid=$(systemctl show -P MainPID vx-muro)
    uid=$(awk '$1 == "Uid:" { print $2 }' "/proc/$pid/status")
    gid=$(awk '$1 == "Gid:" { print $2 }' "/proc/$pid/status")
    echo "pid=$pid uid=$uid gid=$gid"
    cmdline=$(tr '\0' ' ' <"/proc/$pid/cmdline")
    echo "cmdline=$cmdline"
    awk '$1 == "NoNewPrivs:" || $1 == "Seccomp:" || $1 == "CapEff:" { sub(":", "=", $1); printf "%s%s ", $1, $2 } END { print "" }' "/proc/$pid/status"
    service_userns=$(readlink "/proc/$pid/ns/user")
    init_userns=$(readlink /proc/1/ns/user)
    if [ "$service_userns" = "$init_userns" ]; then echo "userns=shared"; else echo "userns=private"; fi
    # read_as_service <path>: can the service's UID and GID, without root's groups, read it?
    read_as_service() {
        if setpriv --reuid="$uid" --regid="$gid" --clear-groups cat "$1" >/dev/null 2>&1; then echo readable; else echo denied; fi
    }
    # shellcheck disable=SC2312 # read_as_service handles its own failure and always prints readable or denied
    echo "key path: $(read_as_service /etc/puppetlabs/puppet/ssl/vx-muro/vx-muro.key)"
    # shellcheck disable=SC2312 # as above
    echo "key credential: $(read_as_service /run/credentials/vx-muro.service/key)"
    store=$(stat -c '%a %u' /var/lib/private/vx-muro/vx-muro.db)
    echo "store: $store" ;;
*:fake-systemd)
    mkdir -p /run/systemd/system /run/vxmtest
    cat >/usr/bin/systemctl <<'EOF'
#!/bin/sh
echo "$*" >>/run/vxmtest/systemctl.log
case "$1" in
is-active) [ -e /run/vxmtest/active ] ;;
is-enabled) [ -e /run/vxmtest/enabled ] ;;
*)
    if [ -e /run/vxmtest/fail ]; then
        echo "systemctl $*: failing on purpose (test)" >&2
        exit 1
    fi
    if [ "$1 $2" = "disable --now" ]; then rm -f /run/vxmtest/enabled /run/vxmtest/active; fi ;;
esac
EOF
    chmod 0755 /usr/bin/systemctl
    : >/run/vxmtest/systemctl.log ;;
*:calls)
    # shellcheck disable=SC2312 # grep exits 1 when no call matches; the empty list is the answer
    echo "vx-muro: $(grep -w vx-muro /run/vxmtest/systemctl.log | LC_ALL=C sort -u | paste -sd, -)"
    # shellcheck disable=SC2312 # as above
    echo "other: $(grep -vw vx-muro /run/vxmtest/systemctl.log | LC_ALL=C sort -u | paste -sd, -)"
    : >/run/vxmtest/systemctl.log ;;
*)
    echo "pkgtool.sh: unknown command '$cmd' for $kind" >&2
    exit 2 ;;
esac
