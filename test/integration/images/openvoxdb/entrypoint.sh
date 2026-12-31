#!/bin/bash
# Get a certificate from the CA, configure TLS and PostgreSQL, run OpenVoxDB.
set -euo pipefail
export PATH=/opt/puppetlabs/server/bin:/opt/puppetlabs/puppet/bin:$PATH

certname=${HOSTNAME%%.*}
cat >/etc/puppetlabs/puppet/puppet.conf <<CONF
[main]
certname = $certname
server = ${VXM_CA_HOST:?VXM_CA_HOST must name the CA server}
CONF
until puppet ssl bootstrap --waitforcert 5 >/dev/null; do sleep 3; done
# Copies the agent certificate into /etc/puppetlabs/puppetdb/ssl and
# configures jetty.ini for HTTPS on 0.0.0.0:8081.
puppetdb ssl-setup -f

cat >/etc/puppetlabs/puppetdb/conf.d/database.ini <<CONF
[database]
subname = //${PGHOST:?}:5432/${PGDATABASE:?}
username = ${PGUSER:?}
password = ${PGPASSWORD:?}
CONF
chown puppetdb:puppetdb /etc/puppetlabs/puppetdb/conf.d/database.ini
chmod 0600 /etc/puppetlabs/puppetdb/conf.d/database.ini

until (exec 3<>"/dev/tcp/$PGHOST/5432") 2>/dev/null; do sleep 2; done
exec puppetdb foreground
