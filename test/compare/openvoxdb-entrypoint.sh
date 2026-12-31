#!/bin/bash
# Entrypoint for OpenVoxDB in `task compare` (scripts/compare.sh), run in the
# vxmi-openvoxdb image with the host's network. It serves TLS with the load
# generator's test PKI (mounted at /opt/vxmc/pki) instead of bootstrapping a
# certificate from a Puppet CA, sizes the JVM heap to VXMC_HEAP and pins the
# JVM to VXMC_CPUS before it starts, so the JVM sizes its thread pools to them.
set -euo pipefail
export PATH=/opt/puppetlabs/server/bin:/opt/puppetlabs/puppet/bin:$PATH
: "${VXMC_CPUS:?}" "${VXMC_HEAP:?}" "${VXMC_PDB_PORT:?}" "${VXMC_PDB_HTTP_PORT:?}" "${VXMC_PG_PORT:?}" "${VXMC_PG_PASSWORD:?}"

conf=/etc/puppetlabs/puppetdb/conf.d
ssl=/etc/puppetlabs/puppetdb/ssl
install -d -o puppetdb -g puppetdb -m 0700 "$ssl"
install -o puppetdb -g puppetdb -m 0600 /opt/vxmc/pki/server.key "$ssl/private.pem"
install -o puppetdb -g puppetdb -m 0644 /opt/vxmc/pki/server.pem "$ssl/public.pem"
install -o puppetdb -g puppetdb -m 0644 /opt/vxmc/pki/ca.pem "$ssl/ca.pem"

cat >"$conf/jetty.ini" <<CONF
[jetty]
host = 127.0.0.1
port = $VXMC_PDB_HTTP_PORT
ssl-host = 127.0.0.1
ssl-port = $VXMC_PDB_PORT
ssl-key = $ssl/private.pem
ssl-cert = $ssl/public.pem
ssl-ca-cert = $ssl/ca.pem
access-log-config = /etc/puppetlabs/puppetdb/request-logging.xml
CONF

cat >"$conf/database.ini" <<CONF
[database]
subname = //127.0.0.1:$VXMC_PG_PORT/openvoxdb
username = openvoxdb
password = $VXMC_PG_PASSWORD
CONF
chown puppetdb:puppetdb "$conf/database.ini"
chmod 0600 "$conf/database.ini"

sed -i "s/^JAVA_ARGS=.*/JAVA_ARGS=\"-Xms$VXMC_HEAP -Xmx$VXMC_HEAP -Djdk.tls.ephemeralDHKeySize=2048\"/" /etc/sysconfig/puppetdb
chown -R puppetdb:puppetdb /opt/puppetlabs/server/data/puppetdb

until (exec 3<>"/dev/tcp/127.0.0.1/$VXMC_PG_PORT") 2>/dev/null; do sleep 0.5; done
exec taskset -c "$VXMC_CPUS" puppetdb foreground
