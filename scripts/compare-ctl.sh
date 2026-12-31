#!/usr/bin/env bash
# Usage: compare-ctl.sh drive|pause|stop|resume|go10k|status|key <run>
#
# Pause, stop and resume a compare run (scripts/compare.sh) from any shell, so
# the machine can be used in between. State lives in <out>/<run>/ctl/:
#   paused     present while the run is paused
#   stopped    present once the run was stopped, until it is started again
#   go-10k     present once `task compare:10k` allowed the 10,000-host part
#   phase      small, waiting-10k, large, ceilings or complete
#   driver.pid the driver, which runs the matrix and then the ceilings and,
#              while paused, waits; driver.log its output
#   waiting    what the driver waits for before a phase (another run holding
#              the machine, or the provenance having changed), while it does
#   failed     the phase the driver gave up on, and why
#   force-supersede  a FORCE=1 resume's leave for the next phase to
#              supersede finished units; that phase consumes it
#   retry-now  a resume's word to a driver waiting to retry a phase: retry now
#   settings   the task variables the run was started with (NAME=VALUE lines)
#
# The compare family's task variables (BACKENDS, DURATION, IDLE, MEMORY_MB,
# BACKEND_CPUS, CLIENT_CPUS, DATA_DIR) reach the background phases through
# ctl/settings: the first resume or go10k records those given to it
# (VXMC_SET_<NAME>, from .taskfiles/perf.yml) and every phase, plan and
# estimate passes them to `task`. A later one naming a different value is
# refused; FORCE=1 replaces the recorded value. A run without the file runs
# on the defaults. A value holding " $ ` \ a newline or {{ is refused: task
# or the shell of compare.sh's task would evaluate it. (task expands {{…}} in a
# task variable itself, before this script sees it.)
#
#   pause   mark the run paused, SIGTERM the run's scripts/compare.sh (its
#           trap stops the unit under way, removes the containers and deletes
#           the unit's data; the unit runs again later), wait for it to end,
#           check that no container or generator of the run is left
#   stop    end the run: its driver, the phase and the unit under way (as pause
#           does). The run is then stopped, not paused; its finished units stay,
#           and a resume or go10k starts a new driver for the rest
#   resume  clear the mark; start the driver if none is running
#   go10k   allow the 10,000-host part (the matrix's scenarios of 10,000 hosts
#           or more, then the ceilings) and resume
#   drive   the driver itself (resume starts it in the background). Its
#           phases: small (compare:matrix's scenarios under 10,000 hosts),
#           large (its others), ceilings (compare:ceilings), all with
#           RUN=<run>; large waits for go-10k. A phase is finished when
#           every unit of its scenarios is finished (done, failed, guarded
#           or skipped), whatever scripts/compare.sh's exit code (it ends 1
#           after a failed unit: its summary reports it); one stopped by a
#           pause or refused by the machine's lock (exit 75) runs again, as
#           does one that left units unfinished, after 1, 2, 4, 8, 15 and
#           30 minutes (a resume retries at once); after that
#           seventh try the driver stops, the run failed at that phase
#           (resume tries again). Finished units are skipped, so a phase run
#           again picks up where it was. The driver also stops failed when
#           `task --dry` gives it no scenarios
#   status  the run's state (complete, with every unit finished; failed;
#           paused; driver not running; not started; waiting at the gate;
#           waiting for the machine or for the provenance; running), the
#           phase, whether a unit is running, the ETA, and a warning when
#           this checkout's provenance no longer matches the run's (a resume
#           would supersede finished units)
#   key     the parts of the provenance key this checkout gives now (JSON)
#
# A resume (go10k too) of a run with a versions.json also refuses settings,
# given, recorded or default, other than those it says the run was measured
# with; FORCE=1 to go on.
#
# One that starts a driver also refuses (exit 2, FORCE=1 or not) a VXMC_GUARD_*
# limit that the guard cannot read: compare.sh would refuse it in every phase,
# and the driver would try again with the environment it started with.
#
# A resume, and the driver before each phase, refuse to go on while the
# provenance differs from the run's recorded one, since the next phase
# would move every finished unit it covers to superseded/; FORCE=1 to
# resume (and supersede) anyway. When the provenance cannot be checked (the
# key command or jq fails), a resume is refused, FORCE=1 or not, and the
# driver waits.
#
# This script is not part of the harness's provenance key (scripts/compare.sh
# and the generator are), so changing it does not make finished units rerun.
# VXMC_CTL_OUT (default <repo>/.test-output/compare; the Taskfile passes
# {{.TEST_DIR}}/compare, as `task compare` writes there), VXMC_CTL_PHASES (the
# phases' commands, ';'-separated: small, large, ceilings), VXMC_CTL_SCENARIOS
# (their scenarios, likewise) with VXMC_CTL_BACKENDS, VXMC_CTL_BACKOFF (the
# retries' waits, in seconds) and VXMC_CTL_CONTAINERS (the containers that
# must be gone after a pause) exist for testing.
set -euo pipefail
cmd=${1:?usage: compare-ctl.sh drive|pause|stop|resume|go10k|status|key <run>}
run=${2:?run name required}
[[ "$run" =~ ^[A-Za-z0-9._-]+$ ]] || { echo "run name $run: letters, digits, . _ - only" >&2; exit 2; }
root=$(cd "$(dirname "$0")/.." && pwd)
out=$(realpath -m "${VXMC_CTL_OUT:-$root/.test-output/compare}")
ctl=$out/$run/ctl
containers=${VXMC_CTL_CONTAINERS-vxmc-vx-muro vxmc-openvoxdb vxmc-postgres}
phases=${VXMC_CTL_PHASES:-}
setting_names='BACKENDS DURATION IDLE MEMORY_MB BACKEND_CPUS CLIENT_CPUS DATA_DIR'
# What scripts/compare.sh takes as BACKENDS. Kept here as well: moving it to a
# file they share would change the provenance key.
valid_backends='vx-muro vx-muro-queued openvoxdb'
# FORCE=1, from the control tasks (their task variable, else the exported
# one) or from the environment of a direct call.
force=${VXMC_FORCE:-${FORCE:-}}

# evaluated VALUE: task or a shell would not take VALUE as it is.
evaluated() { [[ "$1" = *[\"\$\`\\$'\n']* ]] || [[ "$1" = *'{{'* ]]; }

# load_settings: ctl/settings into recorded (by name) and settings_args (the
# NAME=VALUE arguments for `task`). Fails on a line that is not a setting.
declare -A recorded=()
settings_args=()
load_settings() {
    local line
    recorded=() settings_args=()
    [[ -e "$ctl/settings" ]] || return 0
    # A directory opens but does not read, which would pass for no settings.
    if [[ ! -f "$ctl/settings" ]] || [[ ! -r "$ctl/settings" ]]; then
        echo "$ctl/settings: cannot be read" >&2
        return 1
    fi
    while IFS= read -r line; do
        [[ -n "$line" ]] || continue
        # shellcheck disable=SC2310 # predicate: its status is the condition
        if [[ "$line" != *=* ]] || [[ " $setting_names " != *" ${line%%=*} "* ]] || evaluated "${line#*=}"; then
            echo "$ctl/settings: not a setting: $line" >&2
            return 1
        fi
        recorded[${line%%=*}]=${line#*=}
        settings_args+=("$line")
    done <"$ctl/settings"
}

# plan_why: why plan failed.
plan_why() {
    local why
    # shellcheck disable=SC2310 # load_settings returns its failures itself
    if why=$(load_settings 2>&1); then
        echo "\`task --dry\` gave no scenarios for compare:matrix or compare:ceilings; run it by hand to see why"
    else
        echo "$why"
    fi
}

# target BACKEND: what a BACKENDS name measures.
target() {
    case "$1" in
    vx-muro) echo "$1 (default mode: a command is answered once stored)" ;;
    vx-muro-queued) echo "$1 (vx-muro with command_ack: queued: answered once queued)" ;;
    openvoxdb) echo "$1 (stock OpenVoxDB with PostgreSQL)" ;;
    *) echo "$1" ;;
    esac
}

# listed LIST: the words of LIST, separated by commas.
listed() {
    local words
    read -r -a words <<<"$1"
    printf -v words '%s, ' "${words[@]}"
    echo "${words%, }"
}

# check_backends LIST: exit unless LIST names only backends compare.sh takes.
check_backends() {
    local b list why=''
    read -r -a list <<<"$1"
    [[ "${#list[@]}" -gt 0 ]] || why='no backend given'
    for b in "${list[@]}"; do
        [[ " $valid_backends " = *" $b "* ]] || { why="unknown backend $b"; break; }
    done
    [[ -n "$why" ]] || return 0
    echo "BACKENDS: $why; valid backends: $valid_backends (separated by spaces)" >&2
    exit 2
}

# check_settings: exit unless every setting given now can be passed on and,
# for a run with a record, is what it holds (or FORCE=1 replaces it).
check_settings() {
    local name var value was
    # shellcheck disable=SC2310 # load_settings returns its failures itself
    load_settings || exit 1
    for name in $setting_names; do
        var=VXMC_SET_$name
        value=${!var:-}
        [[ -n "$value" ]] || continue
        # shellcheck disable=SC2310 # predicate: its status is the condition
        if evaluated "$value"; then
            echo "$name: a value holding \" \$ \` \\ a newline or {{ would be evaluated; not accepted" >&2
            exit 2
        fi
        [[ "$name" != BACKENDS ]] || check_backends "$value"
        # Nothing to contradict: no record yet, or FORCE=1 replaces it.
        if [[ ! -e "$ctl/settings" ]] || [[ "$force" = 1 ]]; then continue; fi
        was=${recorded[$name]:-}
        [[ "$value" != "$was" ]] || continue
        if [[ -n "$was" ]]; then was="$name=$was"; else was="$name at its default"; fi
        echo "run $run was started with $was, not $name=$value: leave $name out, or replace it with FORCE=1 (finished units measured differently then run again)" >&2
        exit 1
    done
    # A record from before this check.
    if [[ -z "${VXMC_SET_BACKENDS:-}" ]] && [[ -n "${recorded[BACKENDS]:-}" ]]; then
        check_backends "${recorded[BACKENDS]}"
    fi
}

# merge_settings: settings_args into what the run goes on with: the recorded
# settings, replaced by those given now (check_settings has allowed them).
merge_settings() {
    local name var value
    settings_args=()
    for name in $setting_names; do
        var=VXMC_SET_$name
        value=${!var:-${recorded[$name]:-}}
        [[ -z "$value" ]] || settings_args+=("$name=$value")
    done
}

# check_measured LIVE: exit unless the settings the phases will use are those
# the run's versions.json says it was measured with: a phase moves every
# finished unit that differs to superseded/. With a LIVE driver the phases
# keep its environment, so only the task variables are checked. A run without
# versions.json, and a setting it does not hold, have nothing to differ from.
check_measured() {
    local v=$out/$run/versions.json keys line key was
    keys='paced idle memory_budget_mb backend_cpus client_cpus'
    [[ -n "$1" ]] || keys+=' ceiling_rates ceiling_step ceiling_sizes noise_max_cores noise_max_swap_mib_per_sec'
    [[ -s "$v" ]] || return 0
    local measured=()
    # key_drift has read the file, so it is JSON.
    line=$(jq -r --arg keys "$keys" '.common as $c | $keys | split(" ")[] | select($c[.] != null) | "\(.)=\($c[.])"' "$v") || exit 1
    [[ -z "$line" ]] || mapfile -t measured <<<"$line"
    [[ "${#measured[@]}" -gt 0 ]] || return 0

    merge_settings
    local args backend_cpus client_cpus
    # shellcheck disable=SC2310 # the status is the condition
    if ! args=$(dry_args compare:matrix) || [[ -z "$args" ]]; then
        echo "run $run: cannot check the settings: \`task --dry compare:matrix\` gave no arguments; not resuming" >&2
        exit 1
    fi
    # shellcheck disable=SC2312 # field is an awk column pick
    backend_cpus=$(field "$args" 10) client_cpus=$(field "$args" 11)
    if [[ -z "$backend_cpus" ]] || [[ -z "$client_cpus" ]]; then default_cpus; fi
    local -A now=(
        [paced]=$(field "$args" 7) [idle]=$(field "$args" 8) [memory_budget_mb]=$(field "$args" 9)
        [backend_cpus]=$backend_cpus [client_cpus]=$client_cpus
        [ceiling_rates]=${VXMC_CEILING_RATES:-$ceiling_rates_default}
        [ceiling_step]=${VXMC_CEILING_STEP:-$ceiling_step_default}
        [ceiling_sizes]=${VXMC_CEILING_SIZES:-}
        [noise_max_cores]=${VXMC_NOISE_MAX_CORES:-$noise_max_cores_default}
        [noise_max_swap_mib_per_sec]=${VXMC_NOISE_MAX_SWAP:-$noise_max_swap_default}
    )
    local -A names=(
        [paced]=DURATION [idle]=IDLE [memory_budget_mb]=MEMORY_MB
        [backend_cpus]=BACKEND_CPUS [client_cpus]=CLIENT_CPUS
        [ceiling_rates]=VXMC_CEILING_RATES [ceiling_step]=VXMC_CEILING_STEP [ceiling_sizes]=VXMC_CEILING_SIZES
        [noise_max_cores]=VXMC_NOISE_MAX_CORES [noise_max_swap_mib_per_sec]=VXMC_NOISE_MAX_SWAP
    )
    local differs=''
    for line in "${measured[@]}"; do
        key=${line%%=*} was=${line#*=}
        [[ "$was" = "${now[$key]}" ]] || differs+="  ${names[$key]}: measured with ${was:-the default}, would now be ${now[$key]:-the default}"$'\n'
    done
    [[ -n "$differs" ]] || return 0
    echo "run $run was measured with other settings than it would go on with:" >&2
    printf '%s' "$differs" >&2
    echo "Give the measured values (task variables; VXMC_ ones exported), or go on with FORCE=1 (finished units measured differently then run again)." >&2
    exit 1
}

# task_args TASK: the arguments `task TASK` gives scripts/compare.sh, from
# `task --dry`; split on `" "`, field 1 is the script and fields 5, 6 and 7
# the scenarios, backends and paced phase.
task_args() {
    # shellcheck disable=SC2310 # load_settings returns its failures itself
    load_settings || return 1
    dry_args "$1"
}

# dry_args TASK: task_args with the settings in settings_args as they are.
dry_args() {
    light task -d "$root" --dry --verbose "$1" RUN="$run" "${settings_args[@]}" 2>&1 | grep -o 'compare.sh" .*' | head -1
}

# light CMD...: run CMD at the lowest priority on the run's generator CPUs
# (from its versions.json; anywhere before the run has one), so that this
# script's own work never takes the backends' CPUs during a unit.
light() {
    local cpus
    cpus=$(jq -r '.common.client_cpus // empty' "$out/$run/versions.json" 2>/dev/null || true)
    if [[ -n "$cpus" ]]; then nice -n 19 taskset -c "$cpus" "$@"; else nice -n 19 "$@"; fi
}
field() { awk -F'" "' -v i="$2" '{print $i}' <<<"$1"; }

# plan: the phases' scenarios and backends: compare:matrix's scenarios
# under 10,000 hosts (small) and the others (large), with its backends
# (backends); compare:ceilings' scenarios (ceil) and backends (ceil_backends).
# Fails when `task --dry` gives no scenarios for either task.
plan() {
    local sc m c
    if [[ -n "${VXMC_CTL_SCENARIOS:-}" ]]; then
        IFS=';' read -r small large ceil <<<"$VXMC_CTL_SCENARIOS"
        backends=${VXMC_CTL_BACKENDS:?VXMC_CTL_BACKENDS required with VXMC_CTL_SCENARIOS} ceil_backends=$VXMC_CTL_BACKENDS
        return
    fi
    # shellcheck disable=SC2310 # the && and || chain checks both assignments; set -e is not wanted inside task_args here
    m=$(task_args compare:matrix) && c=$(task_args compare:ceilings) || return 1
    # shellcheck disable=SC2310,SC2312 # field is an awk column pick; an empty column is exactly what this tests
    [[ -n "$(field "$m" 5)" ]] && [[ -n "$(field "$c" 5)" ]] || return 1
    small='' large=''
    for sc in $(field "$m" 5); do
        # Below 10,000: at most four digits. Anything else counts as large.
        # shellcheck disable=SC2312 # cut is a string helper over a scenario word
        if [[ "$(cut -d: -f2 <<<"$sc")" =~ ^[0-9]{1,4}$ ]]; then small="$small $sc"; else large="$large $sc"; fi
    done
    # shellcheck disable=SC2312 # field is an awk column pick over the task --dry lines plan checked above
    backends=$(field "$m" 6) ceil=$(field "$c" 5) ceil_backends=$(field "$c" 6)
}

# units SCENARIOS BACKENDS: the unit directories, relative to the run, that
# scripts/compare.sh runs for them (PROFILE-hHOSTS/BACKEND/rK, and
# KIND-c-hHOSTS/BACKEND/r1 for a ceiling KIND:HOSTS).
units() {
    local sc kind hosts profile repeats k b
    for sc in $1; do
        case "$sc" in
        rate:* | size:*)
            IFS=: read -r kind hosts <<<"$sc"
            profile=$kind-c repeats=1
            ;;
        *) IFS=: read -r profile hosts repeats <<<"$sc" ;;
        esac
        for ((k = 1; k <= repeats; k++)); do
            for b in $2; do echo "$profile-h$hosts/$b/r$k"; done
        done
    done
}

# phase_units NAME: phase NAME's units (after plan).
phase_units() {
    case "$1" in
    small) units "$small" "$backends" ;;
    large) units "$large" "$backends" ;;
    ceilings) units "$ceil" "$ceil_backends" ;;
    *) echo "phase_units: unknown phase $1" >&2; return 2 ;;
    esac
}

# all_units: every phase's units (after plan).
all_units() { phase_units small; phase_units large; phase_units ceilings; }

# unfinished: how many of the units (relative to the run) on stdin are not
# finished.
unfinished() {
    local u n=0
    # shellcheck disable=SC2310 # predicate: its status is the condition
    while read -r u; do finished "$out/$run/$u" || n=$((n + 1)); done
    echo "$n"
}

# run_phase NAME: run one phase (VXMC_CTL_PHASES, ';'-separated, replaces
# the three for testing).
run_phase() {
    if [[ -n "$phases" ]]; then
        local cmds
        IFS=';' read -r -a cmds <<<"$phases"
        case "$1" in small) ${cmds[0]} ;; large) ${cmds[1]} ;; ceilings) ${cmds[2]} ;; *) echo "run_phase: unknown phase $1" >&2; return 2 ;; esac
        return
    fi
    # shellcheck disable=SC2310 # load_settings returns its failures itself
    load_settings || return 1
    case "$1" in
    small) task -x -d "$root" compare RUN="$run" SCENARIOS="${small# }" "${settings_args[@]}" ;;
    large) task -x -d "$root" compare RUN="$run" SCENARIOS="${large# }" "${settings_args[@]}" ;;
    ceilings) task -x -d "$root" compare:ceilings RUN="$run" "${settings_args[@]}" ;;
    *) echo "run_phase: unknown phase $1" >&2; return 2 ;;
    esac
}
mkdir -p "$ctl"

# publish NAME TEXT: replace ctl/NAME whole. The driver and status read these
# files at any moment, so none is ever written in place. The driver, one per
# run, writes all but settings, which resume writes.
publish() {
    echo "$2" >"$ctl/$1.new"
    mv "$ctl/$1.new" "$ctl/$1"
}

# shellcheck disable=SC2312 # date only stamps a message or a timing and does not fail
say() { printf '%s %s\n' "$(date +%H:%M:%S)" "$*"; }

# mains: the run's scripts/compare.sh main processes (not its subshells,
# whose parent is a compare.sh too): argv[1] ends in scripts/compare.sh and
# argv[3] is the run.
mains() {
    local p ppid
    for p in /proc/[0-9]*; do
        p=${p#/proc/}
        # A process that exits during the scan is skipped (the braces catch
        # the redirection's own error).
        { mapfile -d '' -t argv <"/proc/$p/cmdline"; } 2>/dev/null || continue
        if [[ "${#argv[@]}" -lt 4 ]] || [[ "${argv[1]}" != */scripts/compare.sh ]] || [[ "${argv[3]}" != "$run" ]]; then
            continue
        fi
        # Not a subshell of one: its parent is not a compare.sh (flock(1),
        # which runs it holding the machine's lock, names it in its own
        # arguments, so compare by the parent's script argument).
        ppid=$(awk '{print $4}' "/proc/$p/stat" 2>/dev/null) || continue
        { mapfile -d '' -t pargv <"/proc/$ppid/cmdline"; } 2>/dev/null || pargv=()
        [[ "${#pargv[@]}" -lt 2 ]] || [[ "${pargv[1]}" != */scripts/compare.sh ]] || continue
        echo "$p"
    done
}

# drivers: the run's driver processes: the last arguments are
# scripts/compare-ctl.sh drive <run>. Not from driver.pid, which a driver
# writes only once it holds its lock: this finds the nohup and flock that
# start it as well.
drivers() {
    local p
    for p in /proc/[0-9]*; do
        p=${p#/proc/}
        # As in mains: a process that exits during the scan is skipped.
        { mapfile -d '' -t argv <"/proc/$p/cmdline"; } 2>/dev/null || continue
        if [[ "${#argv[@]}" -ge 4 ]] && [[ "${argv[-3]}" = */scripts/compare-ctl.sh ]] &&
            [[ "${argv[-2]}" = drive ]] && [[ "${argv[-1]}" = "$run" ]]; then
            echo "$p"
        fi
    done
}

# leftovers: containers and generator processes of the run still there.
leftovers() {
    local c
    for c in $containers; do
        podman container exists "$c" && echo "container $c"
    done
    pgrep -af "[/]$run/bin/load " || true
}

# poll is how often (seconds) the driver looks again while it waits;
# compare_lock is scripts/compare.sh's machine-wide lock.
poll=${VXMC_CTL_POLL:-15}
backoff=${VXMC_CTL_BACKOFF:-60 120 240 480 900 1800}
compare_lock=${VXMC_COMPARE_LOCK:-/tmp/vx-muro-compare.lock}
# machine_busy stops the driver, failed, when the lock's names are not safe
# to use: flock could not take another user's lock, which would read as a run
# that holds the machine.
machine_busy() {
    local why
    # shellcheck disable=SC2310 # predicate: its status is the condition
    if ! why=$(own_files "$compare_lock" "$compare_lock.owner" 2>&1); then
        publish failed "$name ($why)"
        say "$why; the driver stops"
        rm -f "$ctl/driver.pid"
        exit 1
    fi
    ! flock -n "$compare_lock" true
}

# note TEXT: record what the driver waits for before phase $name in
# ctl/waiting (status shows it), and log it when it changes and every 20
# polls (5 minutes at the default poll) while it lasts. status reads the file
# at any moment, so it is replaced whole, and before the line is logged.
noted=0
note() {
    local last=''
    [[ ! -e "$ctl/waiting" ]] || last=$(cat "$ctl/waiting")
    publish waiting "$1"
    if [[ "$1" != "$last" ]] || [[ "$noted" -ge 20 ]]; then
        say "phase $name waits: $1"
        noted=0
    fi
    noted=$((noted + 1))
}

# shellcheck source=scripts/compare-fingerprint.sh
. "$root/scripts/compare-fingerprint.sh"

# current_key: this checkout's harness and vx-muro fingerprints, the IDs of
# the images the run uses (its own tags once it has them), the toolchain
# and kernel versions and the machine, as versions.json records them.
current_key() {
    # shellcheck disable=SC2312 # provenance: a tool that fails records an empty value instead of aborting the run
    jq -n --arg harness "$(harness_key)" --arg vxm "$(vx_muro_key)" --arg go "$(go version)" \
        --arg podman "$(podman --version)" --arg kernel "$(uname -r)" --argjson machine "$(machine)" \
        --arg vxm_image "$(image_id "$run" base "$os_src")" \
        --arg pdb_image "$(image_id "$run" openvoxdb "$pdb_src")" \
        --arg pg_image "$(image_id "$run" postgres "$pg_src")" \
        '{harness: $harness, vx_muro_source: $vxm, vx_muro_image: $vxm_image, openvoxdb_image: $pdb_image,
          postgres_image: $pg_image, go: $go, podman: $podman, kernel: $kernel} + $machine'
}

# key_drift: when the run has a versions.json and this checkout's key
# differs, print "N finished units (changed: ...)" that the next phase
# would supersede; print nothing otherwise. Fails when the check cannot be
# made: every caller is in a condition or a substitution, where set -e does
# not stop it. The harness, Go, podman, the kernel, the CPU model or the memory
# changing supersedes every finished unit (a run that recorded no CPU or memory
# is not compared on it); vx-muro's source or image
# alone, its two modes' units; OpenVoxDB's or PostgreSQL's image alone,
# OpenVoxDB's.
key_drift() {
    local v=$out/$run/versions.json now changed all vxm pdb n what
    [[ -s "$v" ]] || return 0
    # shellcheck disable=SC2310 # light's status is returned to the caller
    now=$(light "$0" key "$run") || return 1
    # Three words: what changed for every unit, for vx-muro's, for OpenVoxDB's.
    changed=$(jq -rn --argjson now "$now" --slurpfile rec "$v" '
        def diff($pairs): [ $pairs[] | select(.[0] != .[1]) | .[2] ];
        diff([[$rec[0].common.harness, $now.harness, "harness"], [$rec[0].common.go, $now.go, "go"],
              [$rec[0].common.podman, $now.podman, "podman"], [$rec[0].common.kernel, $now.kernel, "kernel"],
              [$rec[0].common.cpu // $now.cpu, $now.cpu, "cpu"],
              [$rec[0].common.memory // $now.memory, $now.memory, "memory"]]) as $all |
        diff([[$rec[0]."vx-muro".source, $now.vx_muro_source, "vx-muro source"],
              [$rec[0]."vx-muro".image, $now.vx_muro_image, "vx-muro image"]]) as $vxm |
        diff([[$rec[0].openvoxdb.openvoxdb_image, $now.openvoxdb_image, "openvoxdb image"],
              [$rec[0].openvoxdb.postgres_image, $now.postgres_image, "postgres image"]]) as $pdb |
        [($all | join(", ")), ($vxm | join(", ")), ($pdb | join(", "))] | join("|")') || return 1
    IFS='|' read -r all vxm pdb <<<"$changed"
    [[ -n "$all$vxm$pdb" ]] || return 0
    if [[ -n "$all" ]]; then
        n=$(finished_units '*')
    else
        n=0
        [[ -z "$vxm" ]] || n=$((n + $(finished_units vx-muro) + $(finished_units vx-muro-queued)))
        [[ -z "$pdb" ]] || n=$((n + $(finished_units openvoxdb)))
    fi
    what=$all
    [[ -z "$vxm" ]] || what="${what:+$what, }$vxm"
    [[ -z "$pdb" ]] || what="${what:+$what, }$pdb"
    echo "$n finished units (changed: $what)"
}

# finished_units BACKEND: the run's finished units of BACKEND ('*' for all).
finished_units() {
    local n=0 u
    for u in "$out/$run"/*-h*/*/r*; do
        [[ -d "$u" ]] || continue
        [[ "$1" = '*' ]] || [[ "$(basename "$(dirname "$u")")" = "$1" ]] || continue
        # shellcheck disable=SC2310 # predicate: its status is the condition
        if finished "$u"; then n=$((n + 1)); fi
    done
    echo "$n"
}

# One driver on the machine at a time (scripts/compare.sh has its own lock
# for the units); its lock file names the holder.
dlock=${VXMC_CTL_LOCK:-/tmp/vx-muro-compare-driver.lock}
# A probe holds the lock for a moment itself, so probing and taking it wait a
# little (dlock_wait, seconds): only a holder that stays is another driver.
dlock_wait=3
driver_busy() { ! flock -w "$dlock_wait" "$dlock" true; }

driver_alive() {
    local pid
    pid=$(cat "$ctl/driver.pid" 2>/dev/null) || return 1
    kill -0 "$pid" 2>/dev/null && grep -q 'compare-ctl.sh' "/proc/$pid/cmdline" 2>/dev/null
}

# read_state FILE: FILE's text in $why, or status 1 when there is no FILE: the
# driver removes its state files at any moment, so whether there is one is what
# reading it says. A FILE that is there and cannot be read ends the script with
# cat's error.
read_state() {
    why=$(cat "$1" 2>/dev/null) && return 0
    [[ -e "$1" ]] || return 1
    # Read again: for what was written meanwhile, or for cat's error, which
    # counts only while FILE is still there.
    why=$(cat "$1" 2>&1) && return 0
    [[ -e "$1" ]] || return 1
    echo "$why" >&2
    exit 1
}

case "$cmd" in
pause | stop)
    touch "$ctl/paused"
    groups=() again='; it runs again on resume'
    if [[ "$cmd" = pause ]]; then
        say "run $run marked paused: no new unit or phase starts"
    else
        again=''
        say "stopping run $run"
        # Looked for again after each kill: one may have been starting another.
        for _ in $(seq 50); do
            pids=$(drivers)
            [[ -n "$pids" ]] || break
            # A driver's process group holds the phase it runs. Only a group
            # led by a driver: before setsid(1) has made it one, it is still
            # in the group of whoever ran the resume.
            for p in $pids; do
                pgid=$(ps -o pgid= -p "$p") || continue
                [[ "$((pgid))" != "$p" ]] || groups+=("$p")
            done
            # One that has ended since is no error; the next look tells.
            # shellcheck disable=SC2086
            kill -TERM $pids 2>/dev/null || true
            sleep 0.2
        done
        pids=$(drivers)
        [[ -z "$pids" ]] || { echo "the driver is still running after 10 s: $pids" >&2; exit 1; }
        rm -f "$ctl/driver.pid" "$ctl/waiting" "$ctl/retry-now" "$ctl/force-supersede"
    fi
    pids=$(mains)
    if [[ -n "$pids" ]]; then
        say "stopping the unit under way (SIGTERM to scripts/compare.sh $pids)$again"
        # shellcheck disable=SC2086
        kill -TERM $pids
        for _ in $(seq 300); do
            # shellcheck disable=SC2310,SC2312 # mains lists the running compare.sh processes; an empty list (no match) is the answer tested
            [[ -n "$(mains)" ]] || break
            sleep 1
        done
        # shellcheck disable=SC2310,SC2312 # mains lists the running compare.sh processes; an empty list (no match) is the answer tested
        [[ -z "$(mains)" ]] || { echo "scripts/compare.sh still running after 300 s: $(mains)" >&2; exit 1; }
    fi
    # What is left of the phase: a task(1) that was still to start compare.sh
    # would do so once the paused mark is gone.
    for g in "${groups[@]}"; do
        kill -TERM -- "-$g" 2>/dev/null || continue
        for _ in $(seq 300); do
            # A zombie is gone, though nothing may ever reap it.
            ps -e -o pgid=,stat= | awk -v g="$g" '$1 == g && $2 !~ /^Z/ {n = 1} END {exit !n}' || continue 2
            sleep 0.2
        done
        echo "process group $g of the driver is still running after 60 s" >&2
        exit 1
    done
    left=$(leftovers)
    if [[ -n "$left" ]]; then
        echo "left behind after the stop:" >&2
        echo "$left" >&2
        exit 1
    fi
    if [[ "$cmd" = stop ]]; then
        touch "$ctl/stopped"
        rm -f "$ctl/paused"
        say "stopped: no driver, unit, container or generator of $run is running; its finished units are kept"
    else
        say "paused: no unit, container or generator of $run is running"
    fi
    ;;
resume | go10k)
    if [[ "$cmd" = go10k ]] && [[ -e "$ctl/paused" ]]; then
        echo "run $run is paused: resume it first (task compare:resume RUN=$run), then task compare:10k RUN=$run" >&2
        exit 1
    fi
    # shellcheck disable=SC2310 # predicate: its status is the condition
    own_files "$dlock" "$dlock.owner" "$compare_lock" "$compare_lock.owner" || exit 1
    # shellcheck disable=SC2310 # key_drift returns its failures itself
    if ! drift=$(key_drift); then
        echo "run $run: cannot check the provenance (see the error above); not resuming" >&2
        exit 1
    fi
    if [[ -n "$drift" ]] && [[ "$force" != 1 ]]; then
        echo "run $run: this checkout's provenance differs from the run's; resuming would supersede $drift." >&2
        echo "Restore the checkout and toolchain the run started with, or resume anyway with FORCE=1." >&2
        exit 1
    fi
    check_settings
    alive=''
    # shellcheck disable=SC2310 # predicate: its status is the condition
    if driver_alive; then
        alive=1
    elif driver_busy; then
        # shellcheck disable=SC2312 # the echo fallback covers an unreadable or empty owner file; this only words a message
        echo "another compare driver is active ($(grep . "$dlock.owner" 2>/dev/null || echo "lock $dlock")); run $run not started" >&2
        exit 75
    fi
    # A live driver keeps its own limits, whatever this shell has.
    if [[ -z "$alive" ]] && [[ -n "${VXMC_GUARD_MIN_FREE:-}${VXMC_GUARD_MIN_AVAILABLE:-}${VXMC_GUARD_MAX_SWAP_GROWTH:-}" ]]; then
        mkdir -p "$out/.bin"
        (cd "$root" && CGO_ENABLED=0 light go build -o "$out/.bin/load" ./test/load)
        # shellcheck disable=SC2310 # predicate: its status is the condition
        check_guard_limits "$out/.bin/load" || exit 2
    fi
    # shellcheck disable=SC2310 # it exits itself on a difference
    [[ "$force" = 1 ]] || check_measured "$alive"
    # Only now that the run starts or goes on.
    merge_settings
    publish settings "$(printf '%s\n' "${settings_args[@]}")"
    # A DATA_DIR left out by mistake shows only here before hours of units. A
    # plan that cannot be read is the driver's to report.
    # shellcheck disable=SC2310 # see above
    args=$(dry_args compare:matrix || true)
    # shellcheck disable=SC2312 # field is an awk column pick
    read -r -a targets <<<"$(field "$args" 6)"
    # shellcheck disable=SC2312 # target only words a message
    for b in "${targets[@]}"; do say "target: $(target "$b")"; done
    data_dir=$(field "$args" 12)
    [[ -z "$data_dir" ]] || say "stores go under ${data_dir%\"} (DATA_DIR)"
    # After the settings: a driver at the gate plans again with them.
    if [[ "$cmd" = go10k ]]; then
        touch "$ctl/go-10k"
        say "the 10,000-host part of $run is allowed"
    fi
    [[ -z "$drift" ]] || touch "$ctl/force-supersede"
    rm -f "$ctl/paused" "$ctl/stopped"
    if [[ -n "$alive" ]]; then
        touch "$ctl/retry-now"
        # shellcheck disable=SC2312 # the driver is alive, so its pid file exists; this only words a message
        say "resumed: the driver (pid $(cat "$ctl/driver.pid")) continues the run"
    else
        setsid nohup "$0" drive "$run" >>"$ctl/driver.log" 2>&1 </dev/null &
        say "resumed: driver started (pid $!), log $ctl/driver.log"
    fi
    ;;
drive)
    # shellcheck disable=SC2310 # predicate: its status is the condition
    own_files "$dlock" "$dlock.owner" || exit 1
    # Hold the driver lock for the driver's life (flock -o: not passed on).
    if [[ "${VXMC_CTL_LOCKED:-}" != "$dlock" ]]; then
        # shellcheck disable=SC2310 # predicate: its status is the condition
        if driver_busy; then
            # shellcheck disable=SC2312 # the echo fallback covers an unreadable or empty owner file; this only words a message
            echo "another compare driver is active ($(grep . "$dlock.owner" 2>/dev/null || echo "lock $dlock"))" >&2
            exit 75
        fi
        VXMC_CTL_LOCKED=$dlock exec flock -w "$dlock_wait" -o -E 75 "$dlock" "$0" drive "$run"
    fi
    echo "pid $$, run $run" >"$dlock.owner"
    publish driver.pid $$
    rm -f "$ctl/failed" "$ctl/waiting" "$ctl/retry-now"
    # need_plan: plan with the recorded settings, kept in planned, or stop
    # the driver, failed.
    need_plan() {
        # shellcheck disable=SC2310 # predicates: their status is the condition
        if load_settings && planned=${settings_args[*]} && plan; then return 0; fi
        local why
        # shellcheck disable=SC2311 # plan_why handles its one failure itself
        why=$(plan_why)
        publish failed "plan ($why)"
        say "cannot plan the run's phases: $why; the driver stops"
        rm -f "$ctl/driver.pid"
        exit 1
    }
    need_plan
    read -r -a waits <<<"$backoff"
    for name in small large ceilings; do
        if [[ "$name" = large ]] && [[ ! -e "$ctl/go-10k" ]]; then
            publish phase waiting-10k
            say "the 10,000-host part waits for: task compare:10k RUN=$run"
            while [[ ! -e "$ctl/go-10k" ]]; do sleep "$poll"; done
        fi
        publish phase "$name"
        tries=0
        while :; do
            # Wait while paused, while a scripts/compare.sh of the run
            # started elsewhere is still at work, and while any compare run
            # holds the machine (its lock): a phase started then would be
            # refused, and task(1) may not pass that refusal's exit code on.
            # Nor start a phase while the provenance differs from the run's
            # (it would supersede finished units), unless a resume forced it.
            while [[ ! -e "$ctl/force-supersede" ]]; do
                # shellcheck disable=SC2310 # key_drift returns its failures itself
                if ! drift=$(key_drift); then
                    note "cannot check the provenance (see $ctl/driver.log)"
                elif [[ -n "$drift" ]]; then
                    note "provenance changed since the run started: this phase would supersede $drift; restore the tree or resume with FORCE=1"
                else
                    break
                fi
                sleep "$poll"
            done
            # shellcheck disable=SC2310,SC2312 # mains lists the running compare.sh processes; an empty list (no match) is the answer tested
            while [[ -e "$ctl/paused" ]] || [[ -n "$(mains)" ]] || machine_busy; do
                if machine_busy && [[ ! -e "$ctl/paused" ]] && [[ -z "$(mains)" ]]; then
                    note "another compare run holds the machine ($(grep . "$compare_lock.owner" 2>/dev/null || echo "lock $compare_lock"))"
                else
                    rm -f "$ctl/waiting"
                fi
                sleep "$poll"
            done
            rm -f "$ctl/waiting"
            # Plan again if a FORCE=1 resume changed the settings: the
            # BACKENDS, and with them the phase's units, may differ.
            # shellcheck disable=SC2310 # load_settings returns its failures itself
            if ! load_settings || [[ "${settings_args[*]}" != "$planned" ]]; then need_plan; fi
            say "phase $name"
            case "$name" in
            small) phase_scenarios=$small phase_backends=$backends ;;
            large) phase_scenarios=$large phase_backends=$backends ;;
            *) phase_scenarios=$ceil phase_backends=$ceil_backends ;;
            esac
            # shellcheck disable=SC2312 # listed only words a message
            say "phase $name targets $(listed "$phase_backends"); scenarios $(listed "$phase_scenarios")"
            rc=0
            # shellcheck disable=SC2310 # the status is collected into rc and acted on after the call
            run_phase "$name" || rc=$?
            # Only a resume during a retry's wait cuts it short.
            rm -f "$ctl/retry-now"
            if [[ -e "$ctl/paused" ]]; then
                say "paused during phase $name (exit $rc); waiting for resume"
                continue
            fi
            if [[ "$rc" = 75 ]]; then
                say "another compare run holds the machine (exit 75); phase $name waits for it"
                sleep "$poll"
                continue
            fi
            # Finished only on positive evidence: every unit of the phase is
            # finished. The exit code is not evidence either way: compare.sh
            # ends 1 after a failed unit (a finished one), and a compare.sh
            # whose setup fails before any unit leaves units unfinished.
            # Unfinished units are tried again, a bounded number of times.
            # shellcheck disable=SC2312 # units come from the plan; their pipeline status is read through the counts
            total=$(phase_units "$name" | wc -l) left=$(phase_units "$name" | unfinished)
            if [[ "$left" = 0 ]]; then
                say "phase $name finished (exit $rc, $total of $total units finished)"
                rm -f "$ctl/force-supersede"
                break
            fi
            tries=$((tries + 1))
            why="exit $rc, $left of $total units unfinished"
            if [[ "$tries" -gt "${#waits[@]}" ]]; then
                publish failed "$name ($why; tried $tries times)"
                say "phase $name failed ($why; tried $tries times); the driver stops: task compare:resume RUN=$run tries again"
                rm -f "$ctl/force-supersede" "$ctl/driver.pid"
                exit 1
            fi
            wait=${waits[tries - 1]}
            if [[ "$wait" -ge 60 ]]; then delay="$((wait / 60)) min"; else delay="$wait s"; fi
            retry="retrying $name in $delay, at $(date -d "+$wait seconds" +%H:%M:%S) (attempt $((tries + 1)) of $((${#waits[@]} + 1)); last try: $why)"
            publish waiting "$retry"
            say "phase $name did not finish; $retry"
            # A pause or a resume cuts the wait short.
            end=$((SECONDS + wait))
            while [[ "$SECONDS" -lt "$end" ]] && [[ ! -e "$ctl/paused" ]] && [[ ! -e "$ctl/retry-now" ]]; do sleep "$poll"; done
        done
    done
    publish phase complete
    say "run $run complete"
    rm -f "$ctl/driver.pid"
    ;;
key)
    current_key
    ;;
status)
    phase="not started"
    # shellcheck disable=SC2310 # predicate: it exits itself on an error
    if read_state "$ctl/phase"; then phase=$why; fi
    driver=none
    # shellcheck disable=SC2310 # predicate: its status is the condition
    ! driver_alive || driver="pid $(cat "$ctl/driver.pid")"
    # shellcheck disable=SC2310 # mains lists the running compare.sh processes; || true makes an empty list the answer
    running=$(mains | paste -sd, || true)
    # complete only with every unit of every phase finished; never when
    # the Taskfile does not give the units (a warning says so).
    total='' left=0
    # shellcheck disable=SC2310 # predicate: its status is the condition
    if plan; then
        # shellcheck disable=SC2312 # units come from the plan; their pipeline status is read through the counts
        total=$(all_units | wc -l) left=$(all_units | unfinished)
    fi
    # shellcheck disable=SC2310 # predicate: it exits itself on an error
    if read_state "$ctl/failed"; then
        state="failed: $why (see $ctl/driver.log; task compare:resume RUN=$run tries again)"
    elif [[ "$phase" = complete ]] && [[ -z "$total" ]]; then
        state="state unknown: the driver finished, but the run's units could not be listed to check it"
    elif [[ "$phase" = complete ]] && [[ "$left" = 0 ]]; then
        state="complete: $total of $total units finished"
        nfailed=$(all_units | while read -r u; do [[ ! -e "$out/$run/$u/failed" ]] || echo "$u"; done | wc -l)
        [[ "$nfailed" = 0 ]] || state="$state, $nfailed failed"
    elif [[ -e "$ctl/paused" ]]; then
        state=paused
    elif [[ -e "$ctl/stopped" ]] && [[ "$driver" = none ]] && [[ -z "$running" ]]; then
        state="stopped"
        [[ -z "$total" ]] || state="$state: $((total - left)) of $total units finished"
        state="$state (task compare:resume RUN=$run runs the rest)"
    elif [[ "$phase" = complete ]]; then
        state="incomplete: $((total - left)) of $total units finished (task compare:resume RUN=$run runs the rest)"
    elif [[ "$driver" = none ]] && [[ "$phase" != "not started" ]]; then
        state="driver not running (resume with task compare:resume RUN=$run)"
    elif [[ "$phase" = "not started" ]] && [[ "$driver" = none ]]; then
        state="not started (start with task compare:full RUN=$run)"
    elif [[ "$phase" = waiting-10k ]]; then
        state="waiting at gate"
    elif read_state "$ctl/waiting" && [[ -n "$why" ]]; then
        state="waiting: $why"
    else
        state=running
    fi
    echo "run $run: $state; phase $phase; driver $driver; compare.sh ${running:-none}"
    # shellcheck disable=SC2312 # listed only words a message
    [[ -z "$total" ]] || echo "targets: $(listed "$backends")"
    if [[ -z "$total" ]]; then
        # shellcheck disable=SC2312 # plan_why handles its one failure itself
        echo "WARNING: cannot list the run's units ($(plan_why))"
    fi
    # The unit under way, as the run logs it ("== <unit>").
    if [[ -n "$running" ]]; then
        unit=$({ [[ ! -f "$ctl/driver.log" ]] || grep -o ' == .*' "$ctl/driver.log" || [[ $? = 1 ]]; } | tail -1 | cut -c5-)
        [[ -z "$unit" ]] || echo "unit under way: $unit"
    fi
    # shellcheck disable=SC2310 # key_drift returns its failures itself
    if ! drift=$(key_drift); then
        echo "WARNING: cannot check this checkout's provenance against the run's (see the error above)"
    elif [[ -n "$drift" ]]; then
        echo "WARNING: this checkout's provenance differs from the run's: resume would supersede $drift"
    fi
    if [[ "$phase" = waiting-10k ]]; then
        echo "waiting for \`task compare:10k\` (the 10,000-host part; the estimate below is that part's duration once started)"
    fi
    # The ETA (test/compareeta) over the scenarios the two tasks run, built
    # once (rebuilt when its source changes) and run, like the task --dry
    # calls, at the lowest priority on the generator's CPUs, so that a status
    # during a unit does not take the backends' CPUs.
    eta=$out/.bin/compareeta
    # shellcheck disable=SC2312 # a failing find prints nothing, which rebuilds the estimator
    if [[ ! -x "$eta" ]] || [[ -n "$(find "$root/test/compareeta" -name '*.go' -newer "$eta")" ]]; then
        mkdir -p "$out/.bin"
        (cd "$root" && light go build -o "$eta" ./test/compareeta)
    fi
    if [[ -z "$total" ]]; then
        echo "ETA unavailable: no scenarios from \`task --dry\`"
        exit 0
    fi
    # shellcheck disable=SC2312 # task_args output was required non-empty by plan above
    m=$(task_args compare:matrix) c=$(task_args compare:ceilings)
    eta_flags=()
    [[ ! -e "$ctl/paused" ]] || eta_flags=(-paused)
    [[ -z "$running" ]] || eta_flags+=(-active)
    [[ "$phase" != waiting-10k ]] || eta_flags+=(-gated)
    # A prior for a run with nothing finished yet: VXMC_CTL_PRIOR, or the
    # newest other run that has a summary.
    prior=${VXMC_CTL_PRIOR:-$(find "$out" -mindepth 2 -maxdepth 2 -name summary.json -not -path "$out/$run/*" -printf '%T@ %h\n' 2>/dev/null | sort -rn | head -1 | cut -d' ' -f2-)}
    [[ -z "$prior" ]] || eta_flags+=(-prior "$prior")
    # The ceilings' steps: the run's own, as versions.json records them; a run
    # with no record yet takes them as compare.sh would from this shell.
    rates=${VXMC_CEILING_RATES:-$ceiling_rates_default}
    step=${VXMC_CEILING_STEP:-$ceiling_step_default}
    sizes=${VXMC_CEILING_SIZES:-}
    if [[ -s "$out/$run/versions.json" ]]; then
        # jq's // keeps a recorded empty size list (compare.sh's default).
        # A record cut short (key_drift has warned) says nothing of the steps.
        if ! { rates=$(jq -r --arg d "$rates" '.common.ceiling_rates // $d' "$out/$run/versions.json") &&
            step=$(jq -r --arg d "$step" '.common.ceiling_step // $d' "$out/$run/versions.json") &&
            sizes=$(jq -r --arg d "$sizes" '.common.ceiling_sizes // $d' "$out/$run/versions.json"); }; then
            echo "ETA unavailable: cannot read $out/$run/versions.json"
            exit 0
        fi
    fi
    # No list: compare.sh's default, from the size scenario's hosts.
    # shellcheck disable=SC2312 # field is an awk column pick over the same task --dry lines
    for sc in $(field "$m" 5) $(field "$c" 5); do
        [[ -n "$sizes" ]] || [[ "$sc" != size:* ]] || sizes=$(ceiling_sizes_default "${sc#size:}")
    done
    # shellcheck disable=SC2312 # field is an awk column pick over the same task --dry lines
    (cd "$root" && light "$eta" -run "$out/$run" -scenarios "$(field "$m" 5) $(field "$c" 5)" \
        -backends "$(field "$m" 6)" -paced "$(field "$m" 7)" \
        -rates "$rates" -step "$step" -sizes "$sizes" "${eta_flags[@]}")
    ;;
*)
    echo "usage: compare-ctl.sh drive|pause|stop|resume|go10k|status|key <run>" >&2
    exit 2
    ;;
esac
