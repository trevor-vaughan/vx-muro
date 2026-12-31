#!/usr/bin/env bash
# Sourced by integration.sh, k8s/minikube-deploy.sh and clean-all.sh: the names
# of the images the integration tasks build. Some are repeated by
# scripts/compare-fingerprint.sh (the compare scripts' OpenVoxDB image),
# test/integration/compose.yml, k8s/*.yml, k8s/Containerfile.server, the suites
# under test/integration/k8s/ and test/artifact/, and the specs in
# test/artifactsh/ and test/comparectl/.
# shellcheck disable=SC2034  # read by the scripts that source this file

# integration.sh: localhost/vxmi-<name>:latest from test/integration/Containerfile.<name>.
compose_images=(localhost/vxmi-server:latest localhost/vxmi-openvoxdb:latest localhost/vxmi-agent:latest)

# k8s/minikube-deploy.sh. The server image is built on the server-base one;
# the pause-root image only inside a container.
k8s_server_base_image=localhost/vxmk-server-base:test
k8s_server_image=localhost/vxmk-server:test
k8s_agent_image=localhost/vxmk-agent:test
k8s_pause_root_image=localhost/vxmk-pause-root:latest

# Every image above, each before the one it is built on: what clean-all.sh removes.
integration_images=("${compose_images[@]}" "$k8s_server_image" "$k8s_server_base_image" "$k8s_agent_image"
    "$k8s_pause_root_image")
