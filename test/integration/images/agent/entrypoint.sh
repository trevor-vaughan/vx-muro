#!/bin/bash
# Configure the agent (certname = short hostname, CA on VXM_CA_HOST) and the
# external facts the test code reads, then idle.
set -euo pipefail
certname=${HOSTNAME%%.*}
cat >/etc/puppetlabs/puppet/puppet.conf <<CONF
[main]
certname = $certname
server = ${VXM_CA_HOST:?}
ca_server = ${VXM_CA_HOST:?}
CONF
mkdir -p /etc/puppetlabs/facter/facts.d
cat >/etc/puppetlabs/facter/facts.d/vxm.yaml <<CONF
vxm_role: ${VXM_ROLE:?}
vxm_weight: ${VXM_WEIGHT:?}
CONF
exec sleep infinity
