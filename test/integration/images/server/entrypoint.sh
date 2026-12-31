#!/bin/bash
# Entrypoint for every server role (see Containerfile.server).
#   VXM_ROLE=vx-muro    built-in CA; vx-muro beside the server on 127.0.0.1:8081
#   VXM_ROLE=ca         built-in CA only (the cluster test's openvox-ca, k8s/)
#   VXM_ROLE=openvoxdb  CA disabled; terminus pointed at OPENVOXDB_URL
# VXM_DNS_ALT_NAMES (optional, comma-separated) becomes dns_alt_names: the
# names, besides the certname, that clients reach this server by.
# The container is ready (health check) when /run/vxm-ready exists.
set -euo pipefail
# shellcheck source-path=SCRIPTDIR source=vxm-lib.sh
. /usr/local/bin/vxm-lib.sh

role=${VXM_ROLE:?VXM_ROLE must be vx-muro, ca or openvoxdb}
certname=${HOSTNAME%%.*}
alt_names=${VXM_DNS_ALT_NAMES:+dns_alt_names = $VXM_DNS_ALT_NAMES}
rm -f /run/vxm-ready
mkdir -p "$(dirname "$PS_LOG")"
: >"$PS_LOG"

if [[ "$role" = vx-muro ]] || [[ "$role" = ca ]]; then
    cat >/etc/puppetlabs/puppet/puppet.conf <<CONF
[main]
certname = $certname
server = $certname
$alt_names
[server]
autosign = true
CONF
    # vx-muro setup asks this CA for a certificate with "localhost" as an
    # alternative name, and the cluster's compilers and vx-muro certificate
    # carry Service names; the CA refuses those unless told otherwise.
    sed -i 's/^ *# *allow-subject-alt-names: false/    allow-subject-alt-names: true/' "$CA_CONF"
    grep -q '^ *allow-subject-alt-names: true' "$CA_CONF"
elif [[ "$role" = openvoxdb ]]; then
    ca_host=${VXM_CA_HOST:?VXM_CA_HOST must name the CA server}
    cat >/etc/puppetlabs/puppet/puppet.conf <<CONF
[main]
certname = $certname
server = $certname
ca_server = $ca_host
$alt_names
[server]
storeconfigs = true
storeconfigs_backend = puppetdb
CONF
    sed -i \
        -e 's|^puppetlabs.services.ca.certificate-authority-service/certificate-authority-service|#&|' \
        -e 's|^#\(puppetlabs.services.ca.certificate-authority-disabled-service/certificate-authority-disabled-service\)|\1|' \
        /etc/puppetlabs/puppetserver/services.d/ca.cfg
    printf '[main]\nserver_urls = %s\nsoft_write_failure = false\n' "${OPENVOXDB_URL:?}" \
        >/etc/puppetlabs/puppet/puppetdb.conf
    printf -- '---\nserver:\n  facts:\n    terminus: puppetdb\n    cache: yaml\n' \
        >/etc/puppetlabs/puppet/routes.yaml
    until puppet ssl bootstrap --waitforcert 5 >/dev/null; do sleep 3; done
    chown -R puppet:puppet /etc/puppetlabs/puppet/ssl
else
    echo "VXM_ROLE must be vx-muro, ca or openvoxdb, not '$role'" >&2
    exit 1
fi

# puppetserver logs to stdout (foreground); keep a copy the suites can grep.
# shellcheck disable=SC2312 # the tee copy is best effort; puppetserver's own exit status is what wait reports
puppetserver foreground > >(tee -a "$PS_LOG") 2>&1 &
ps_pid=$!
wait_started 0

if [[ "$role" = vx-muro ]]; then
    # Client certificates for the suites and the parity replayer.
    for name in parity reader stranger revokeme revokelive; do
        [[ -s "/etc/puppetlabs/puppet/ssl/certs/$name.pem" ]] ||
            puppetserver ca generate --certname "$name" >/dev/null
    done
    mkdir -p /etc/vx-muro /var/lib/vx-muro /var/lib/vx-muro2 /var/log/vx-muro
    ssl=/etc/puppetlabs/puppet/ssl
    # crl_refresh_interval is short so the revocation suite need not wait 15m.
    # revokeagent, a throwaway agent identity, is a reader so suite 07 can see
    # vx-muro refuse its certificate once the CA revokes it.
    cat >/etc/vx-muro/vx-muro.yaml <<CONF
site: $certname
data_dir: /var/lib/vx-muro
listen: 127.0.0.1:8081
cert: $ssl/vx-muro/vx-muro.pem
key: $ssl/vx-muro/vx-muro.key
trust_bundle: $ssl/certs/ca.pem
crl_source: $ssl/crl.pem
crl_refresh_interval: 2s
identity_map:
  $certname: compiler
  parity: compiler
  revokeme: compiler
  reader: reader
  revokeagent: reader
CONF
    # A second instance for suite 06 (vxm-ctl start vx-muro2): every write
    # misses its 1ns write_timeout (503), and it reads revocations from the
    # CA's CRL endpoint rather than a file.
    cat >/etc/vx-muro/vx-muro2.yaml <<CONF
site: $certname
data_dir: /var/lib/vx-muro2
listen: 127.0.0.1:8082
metrics_listen: 127.0.0.1:9151
cert: $ssl/vx-muro/vx-muro.pem
key: $ssl/vx-muro/vx-muro.key
trust_bundle: $ssl/certs/ca.pem
crl_source: https://$certname:8140/puppet-ca/v1/certificate_revocation_list/ca
crl_refresh_interval: 2s
write_timeout: 1ns
identity_map:
  $certname: compiler
  revokelive: compiler
CONF
    # Exercise the real command: its printed configuration is what we install.
    vx-muro setup --config /etc/vx-muro/vx-muro.yaml >/etc/vx-muro/setup.out
    install_setup_output /etc/vx-muro/setup.out
    # vxm-mode switches between configurations and back to this one.
    cp /etc/puppetlabs/puppet/puppetdb.conf /etc/vx-muro/puppetdb.conf.setup
    cp /etc/puppetlabs/puppet/puppet.conf /etc/vx-muro/puppet.conf.setup
    chown -R puppet:puppet /etc/puppetlabs/puppet/ssl/vx-muro /var/lib/vx-muro /var/lib/vx-muro2 /var/log/vx-muro
    vxm-ctl start
    ps-reload
fi

touch /run/vxm-ready
wait "$ps_pid"
