# shellcheck shell=bash
# Shared by the server scripts. Sourced, not executed.
export PATH=/opt/puppetlabs/server/bin:/opt/puppetlabs/puppet/bin:$PATH
PS_LOG=/var/log/puppetlabs/puppetserver/foreground.log
# shellcheck disable=SC2034 # used by the scripts that source this file
CA_CONF=/etc/puppetlabs/puppetserver/conf.d/ca.conf
STARTED_LINE='Puppet Server has successfully started'

# wait_started N: wait until puppetserver has logged its start more than N times.
wait_started() {
    local before=$1 deadline=$((SECONDS + 300))
    # shellcheck disable=SC2312 # grep -c exits 1 on zero matches but still prints 0, which is the count wanted
    until [[ "$(grep -c "$STARTED_LINE" "$PS_LOG")" -gt "$before" ]]; do
        if [[ "$SECONDS" -ge "$deadline" ]]; then
            echo "puppetserver did not start within 300s" >&2
            return 1
        fi
        sleep 2
    done
}

# install_setup_output FILE: install the puppetdb.conf, routes.yaml and
# puppet.conf [server] lines that `vx-muro setup` printed. Each block starts
# with a "# <path>" header and ends at a blank line.
install_setup_output() {
    local out=$1
    awk '/^# \/etc\/puppetlabs\/puppet\/puppetdb.conf$/{f=1;next} f&&/^$/{exit} f' "$out" \
        >/etc/puppetlabs/puppet/puppetdb.conf
    awk '/^# \/etc\/puppetlabs\/puppet\/routes.yaml$/{f=1;next} f&&/^$/{exit} f' "$out" \
        >/etc/puppetlabs/puppet/routes.yaml
    # [server] is the last section of puppet.conf, so appending lands in it.
    awk '/^# \/etc\/puppetlabs\/puppet\/puppet.conf/{f=1;next} f&&/^$/{exit} f' "$out" \
        >>/etc/puppetlabs/puppet/puppet.conf
    grep -q '^server_urls = https://localhost:' /etc/puppetlabs/puppet/puppetdb.conf
    grep -q 'terminus: puppetdb' /etc/puppetlabs/puppet/routes.yaml
    grep -q '^storeconfigs_backend = puppetdb' /etc/puppetlabs/puppet/puppet.conf
}
