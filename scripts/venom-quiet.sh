#!/usr/bin/env bash
# Sourced by artifacts.sh, integration.sh, integration-k8s.sh and task
# release:test (.taskfiles/release.yml): the llm-mode Venom run, which prints
# nothing for a passing suite.
#
# venom_quiet <suite-name> <log> <venom args...>
#   Runs venom with its output in <log>. On failure prints "FAILED suite
#   <suite-name>:" and the log less blank, PASS, trace and report-file lines,
#   and returns 1.
venom_quiet() {
    local name=$1 log=$2
    shift 2
    venom "$@" >"$log" 2>&1 && return 0
    echo "FAILED suite $name:"
    # grep exits 1 when every line was filtered out; only 2+ is an error.
    grep -v -E '^\s*$|\sPASS$|\[trac\]|^Writing file' "$log" || [[ $? -eq 1 ]]
    return 1
}
