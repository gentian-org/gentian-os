#!/usr/bin/env bash
# =============================================================================
# scripts/lib/driver.sh — step discovery and execution
# =============================================================================
# The installer is a driver over scripts/steps/*.sh. Each step file is
# self-contained and declares a contract in its header:
#
#   # step: A-05-cert-manager
#   # phase: control-plane
#   # requires: A-03-namespaces
#   # provides: cert-manager, ClusterIssuers
#   # mutates: cluster-scoped CRDs, namespace cert-manager
#
# and implements up to three verbs:
#
#   check()   read-only. 0 = already satisfied, 1 = work to do,
#             2 = undefined (not applicable, or not yet answerable).
#   apply()   make it so. Idempotent.
#   destroy() reverse it. Idempotent.
#
# A check() that guards on config it needs — a feature flag, a token, a routing
# mode — returns UNDEFINED when that guard fails, never SATISFIED. Both skip on
# the forward pass, so the distinction costs nothing there; it exists so
# --status can tell "verified present" apart from "never asked".
#
# check() is the load-bearing verb: it reads cluster state and answers whether
# the step's `provides:` already holds. Because state is read from the cluster
# rather than from a local file, a re-run converges and there is no install
# state to keep on disk.
#
# One driver, three directions:
#
#   install.sh              forward; skip where check() is satisfied
#   install.sh --update     identical — convergence IS update
#   install.sh --uninstall  reverse order, destroy() each step
#
# check() must not mutate. --dry-run relies on it: the driver runs every
# check() and prints what apply() would do without calling apply() at all.
#
# Steps are numbered <PHASE>-<NN>: the letter groups them, the number orders
# them WITHIN that group. Inserting a step therefore only ever affects its own
# phase — there is always headroom, because each phase has its own sequence.
# A flat sequence does not have that property: by the time nine steps sit
# between 10 and 17 there is nowhere left to insert without a suffix.
#
# The `# phase:` header carries the readable name for the letter and drives
# --phase selection.
# =============================================================================

[[ -n "${GENTIAN_DRIVER_LOADED:-}" ]] && return 0
GENTIAN_DRIVER_LOADED=1

GENTIAN_STEPS_DIR="${GENTIAN_STEPS_DIR:-${SCRIPT_DIR}/scripts/steps}"

# Driver state. Parallel arrays rather than associative arrays: macOS ships
# bash 3.2, which has no `declare -A`.
_STEP_IDS=()
_STEP_FILES=()

# Set around each step so gentian_report_abort can name the step file to open.
export GENTIAN_CURRENT_STEP=""

# ─── Runtime flags, all driven by install.sh's argument parser ───────────────
GENTIAN_DRY_RUN="${GENTIAN_DRY_RUN:-0}"
GENTIAN_EXPLAIN="${GENTIAN_EXPLAIN:-0}"
GENTIAN_ONLY="${GENTIAN_ONLY:-}"
GENTIAN_FROM="${GENTIAN_FROM:-}"
GENTIAN_UNTIL="${GENTIAN_UNTIL:-}"
GENTIAN_SKIP="${GENTIAN_SKIP:-}"
# Apply even where check() says satisfied — see run_step_forward.
GENTIAN_FORCE="${GENTIAN_FORCE:-0}"
GENTIAN_PHASE="${GENTIAN_PHASE:-}"

# =============================================================================
# Discovery
# =============================================================================

# step_id_of <file> — "scripts/steps/A-05-cert-manager.sh" → "A-05-cert-manager"
step_id_of() {
    local base
    base="$(basename "$1")"
    echo "${base%.sh}"
}

# step_number_of <id> — "B-03-openbao-init" → "B-03"
step_number_of() {
    echo "${1%%-*}-$(echo "$1" | cut -d- -f2)"
}

# step_label_of <id> — "B-03-openbao-init" → "openbao-init". Two segments to
# strip now, not one: the phase letter and the number.
step_label_of() {
    local t="${1#*-}"
    echo "${t#*-}"
}

# step_ordinal_of <id> — a sortable key for --from/--until: "B-03" → "B03".
#
# Compared as a STRING, not arithmetic. Phases order by letter and steps by a
# zero-padded number within the phase, so byte order is the execution order —
# which is the same property the filenames rely on.
step_ordinal_of() {
    local n; n="$(step_number_of "$1")"
    echo "${n//-/}"
}

# discover_steps — populate _STEP_IDS/_STEP_FILES in numeric filename order.
# Ordering is the filename prefix, so the sequence is visible from `ls scripts/steps/`
# without reading any code.
discover_steps() {
    _STEP_IDS=()
    _STEP_FILES=()

    if [[ ! -d "${GENTIAN_STEPS_DIR}" ]]; then
        error "Steps directory not found: ${GENTIAN_STEPS_DIR}"
        return 1
    fi

    local f
    # LC_ALL=C is load-bearing: locale-aware collation ignores punctuation and
    # would reorder these. In the C locale bytes decide, and because the phase is
    # a single letter and the number is zero-padded, byte order IS execution
    # order — A-01 … A-10, then B-01.
    while IFS= read -r f; do
        [[ -n "$f" ]] || continue
        _STEP_IDS+=("$(step_id_of "$f")")
        _STEP_FILES+=("$f")
    done < <(find "${GENTIAN_STEPS_DIR}" -maxdepth 1 -name '[A-Z]-[0-9][0-9]-*.sh' | LC_ALL=C sort)

    if [[ ${#_STEP_IDS[@]} -eq 0 ]]; then
        error "No step files found in ${GENTIAN_STEPS_DIR}"
        return 1
    fi

    # A misspelled --phase would otherwise select nothing and report success,
    # which reads exactly like "there was nothing to do".
    if [[ -n "${GENTIAN_PHASE}" ]]; then
        local known letters
        known="$(step_phases)"
        letters="$(printf '%s\n' "${_STEP_IDS[@]}" | cut -d- -f1 | sort -u)"
        if ! printf '%s\n%s\n' "${known}" "${letters}" | grep -qx "${GENTIAN_PHASE}"; then
            error "Unknown phase: ${GENTIAN_PHASE}"
            error "  Known phases: $(printf '%s' "${known}" | tr '\n' ' ')"
            error "  or by letter:  $(printf '%s' "${letters}" | tr '\n' ' ')"
            return 1
        fi
    fi
}

# step_phases — the declared phases, in execution order.
step_phases() {
    local i ph seen=""
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        ph="$(step_header "${_STEP_FILES[$i]}" phase)"
        [[ -n "${ph}" ]] || continue
        [[ " ${seen} " == *" ${ph} "* ]] && continue
        seen+="${ph} "
        echo "${ph}"
    done
}

# _file_for <id> — the step file backing an id.
_file_for() {
    local i
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        [[ "${_STEP_IDS[$i]}" == "$1" ]] && { echo "${_STEP_FILES[$i]}"; return 0; }
    done
    return 1
}

# step_header <file> <field> — read a `# field: value` contract line.
step_header() {
    sed -n "s/^# $2:[[:space:]]*//p" "$1" | head -1
}

# =============================================================================
# Selection
# =============================================================================

# _in_csv <needle> <csv> — substring-safe membership test on a comma list.
_in_csv() {
    local needle="$1" csv="$2" item
    local IFS=','
    for item in $csv; do
        # Match either the full id or its number, so `--only B-03` and
        # `--only B-03-openbao-init` both work.
        [[ "$item" == "$needle" || "$item" == "$(step_number_of "$needle")" ]] && return 0
    done
    return 1
}

# step_selected <id> — apply --phase / --only / --from / --until / --skip.
step_selected() {
    local id="$1"

    # Phase is a grouping, deliberately NOT part of the ordering key. A step
    # moves between phases by editing one header line; its number and its
    # neighbors' numbers do not change. Encoding the phase into the number
    # would make every re-grouping a renumbering — the problem the numbering
    # gaps and letter suffixes exist to avoid.
    if [[ -n "${GENTIAN_PHASE}" ]]; then
        # Accept either the readable name or the letter: --phase secrets and
        # --phase B select the same steps, because both appear in the numbering
        # an operator is reading off the screen.
        local ph letter
        ph="$(step_header "$(_file_for "${id}")" phase)"
        letter="${id%%-*}"
        [[ "${ph}" == "${GENTIAN_PHASE}" || "${letter}" == "${GENTIAN_PHASE}" ]] || return 1
    fi

    if [[ -n "${GENTIAN_ONLY}" ]]; then
        _in_csv "$id" "${GENTIAN_ONLY}" || return 1
    fi
    if [[ -n "${GENTIAN_SKIP}" ]] && _in_csv "$id" "${GENTIAN_SKIP}"; then
        return 1
    fi
    # String comparison would order "9" after "10"; both are zero-padded, so
    # 10# forces base-10 and avoids octal on values like 08.
    local ord; ord="$(step_ordinal_of "$id")"
    if [[ -n "${GENTIAN_FROM}" ]] && [[ "${ord}" < "$(step_ordinal_of "${GENTIAN_FROM}")" ]]; then
        return 1
    fi
    if [[ -n "${GENTIAN_UNTIL}" ]] && [[ "${ord}" > "$(step_ordinal_of "${GENTIAN_UNTIL}")" ]]; then
        return 1
    fi
    return 0
}

# selected_steps_read_credentials — whether a step this run selects may read a
# bootstrap credential: one without `# credentials: none` in its header. Only
# then does a forward run ask for them, so a run of steps that read none
# (--only A-01,B-01 to switch the kernel's NetworkPolicies) is not asked for a
# master password it never uses. scripts/lint/lint-step-credentials.py keeps
# the header true. A step list that cannot be read answers yes: asking for a
# credential is the old behavior, running a step without one is not.
selected_steps_read_credentials() {
    discover_steps >/dev/null 2>&1 || return 0
    local i
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        step_selected "${_STEP_IDS[$i]}" || continue
        [[ "$(step_header "${_STEP_FILES[$i]}" credentials)" == "none" ]] || return 0
    done
    return 1
}

# =============================================================================
# Reporting
# =============================================================================

# Printed once when the phase changes, so a long run reads as five stages
# rather than thirty-five uncounted steps.
_GENTIAN_LAST_PHASE=""
_phase_banner() {
    local ph="$1"
    [[ -n "${ph}" && "${ph}" != "${_GENTIAN_LAST_PHASE}" ]] || return 0
    _GENTIAN_LAST_PHASE="${ph}"
    echo ""
    echo -e "${CYAN}── ${ph} ───────────────────────────────────────────${NC}"
}

_step_banner() {
    local id="$1" file="$2" provides
    _phase_banner "$(step_header "$file" phase)"
    provides="$(step_header "$file" provides)"
    echo ""
    echo -e "${BOLD}${BLUE}[$(step_number_of "$id")] $(step_label_of "$id")${NC}"
    [[ -n "$provides" ]] && echo "     provides: ${provides}"
    return 0
}

# gentian_run — announce a mutating command, then run it (or not, under
# --dry-run). Steps use this for the commands an operator most wants to see.
# It is deliberately not a general wrapper: a step that pipes or captures
# output should call the command directly.
gentian_run() {
    echo "     + $*"
    if [[ "${GENTIAN_DRY_RUN}" == "1" ]]; then
        return 0
    fi
    "$@"
}

# =============================================================================
# Execution
# =============================================================================

# _load_step <file> — source a step in a clean slate so a verb left over from
# the previous step can never be silently reused.
_load_step() {
    unset -f check apply destroy 2>/dev/null || true
    # shellcheck source=/dev/null
    source "$1"
}

# _has_verb <name>
_has_verb() {
    declare -F "$1" >/dev/null 2>&1
}

# _step_verdict — run the loaded step's check() and return one of the CHECK_*
# codes. Call as: `verdict=0; _step_verdict || verdict=$?`.
#
# A step with no check() is UNDEFINED rather than MISSING: it has not told us
# there is work to do, only that it has no way to say.
#
# What the callers do with that differs, and the forward pass SKIPS it — this
# comment used to claim the opposite, which is worth knowing because it makes
# UNDEFINED dangerous to return for the wrong reason. "This cluster does not
# want this feature" is a correct use. "I could not verify it" is not: the
# step is then skipped silently and the log reads "nothing to do here". B-09
# returned undefined when it could not reach the vault, and the OIDC mount was
# never enabled on a cluster that had asked for one.
_step_verdict() {
    local rc=0
    _has_verb check || return "${CHECK_UNDEFINED}"
    check || rc=$?
    case "$rc" in
        0) return "${CHECK_SATISFIED}" ;;
        2) return "${CHECK_UNDEFINED}" ;;
        3) return "${CHECK_ALWAYS}" ;;
        # Any other nonzero — including a check() that died on `set -e` or a
        # kubectl that could not reach the API — is work to do. Guessing
        # "undefined" there would silently skip a step that was never verified.
        *) return "${CHECK_MISSING}" ;;
    esac
}

# run_step_forward <id> <file>
# Reports check()'s verdict before doing anything, then applies if needed.
run_step_forward() {
    local id="$1" file="$2" start elapsed
    GENTIAN_CURRENT_STEP="$id"

    _load_step "$file"
    _step_banner "$id" "$file"

    if ! _has_verb apply; then
        error "Step ${id} defines no apply()"
        return 1
    fi

    if _has_verb check; then
        local verdict=0
        _step_verdict || verdict=$?
        # --force runs apply() whatever check() concluded.
        #
        # Every step is gated on its own check(), so a check that tests the wrong
        # thing makes its step unreachable: it reports satisfied, apply() never
        # runs, and the only ways out are editing the step or fixing the cluster
        # by hand. That has happened for real — a step whose work was half done
        # reported satisfied and could not be re-run.
        #
        # The verdict is still printed. An operator who forces past a satisfied
        # check should see that it said satisfied.
        if [[ "${GENTIAN_FORCE:-0}" == "1" ]]; then
            case "$verdict" in
                "${CHECK_SATISFIED}") echo "     check: satisfied  →  applying anyway (--force)" ;;
                "${CHECK_UNDEFINED}") echo "     check: undefined  →  applying anyway (--force)" ;;
                "${CHECK_ALWAYS}")    echo "     check: runs every pass  →  applying" ;;
                *)                    echo "     check: not satisfied  →  applying" ;;
            esac
        else
        case "$verdict" in
            "${CHECK_SATISFIED}")
                echo "     check: satisfied  →  skip"
                return 0 ;;
            "${CHECK_UNDEFINED}")
                # Not applicable to this cluster — the feature is off, or there
                # is no install-time artifact. Skipped for the same reason a
                # satisfied step is, and named differently so the log does not
                # claim it verified something.
                echo "     check: undefined (nothing to do here)  →  skip"
                return 0 ;;
            "${CHECK_ALWAYS}")
                echo "     check: runs every pass  →  applying" ;;
            *)
                echo "     check: not satisfied  →  applying" ;;
        esac
        fi
    else
        # A step with no check() cannot be skipped and cannot be dry-run
        # honestly. Steps that only wait on a condition are the legitimate case.
        echo "     check: none  →  applying"
    fi

    if [[ "${GENTIAN_DRY_RUN}" == "1" ]]; then
        echo "     (dry run — not applying)"
        return 0
    fi

    start=$SECONDS
    # Called bare — NOT as `apply || rc=$?`, `if apply`, or `! apply`.
    #
    # Testing a function's exit status by any of those means disables errexit
    # for the whole of its body, and for every function it calls in turn. Under
    # the old `apply || rc=$?` an unchecked command that failed anywhere inside
    # a step — or inside the library functions steps call, which is most of the
    # real work — did not stop that step. Control fell through to its success
    # message, and apply() returned the status of whatever happened to run
    # last, so the driver reported a step that had just failed as satisfied.
    #
    # A-11 did exactly this on every run for as long as anyone had looked: helm
    # printed "cannot be imported into the current release: invalid ownership
    # metadata" and the step answered "[OK] metrics-server installed" on the
    # very next line.
    #
    # Bare, errexit is live again. A failing command ends the run where it
    # failed, and gentian_report_abort names that command, this step's file,
    # and the whole call stack — strictly more than the "apply() returned N"
    # this used to print. A step that fails deliberately, by printing its own
    # diagnosis and returning nonzero, still gets the last word: the trap stays
    # silent for `return N` on purpose and adds only the step-scoped follow-up
    # that its own message cannot know.
    #
    # destroy() keeps the tested form on the reverse pass, and check()'s
    # verdict keeps it too. Both are deliberate: a teardown must survive absent
    # objects, and a check that fails is answering the question, not erroring.
    apply
    elapsed=$((SECONDS - start))
    echo -e "     ${GREEN}✓${NC} ${elapsed}s"
}

# run_step_reverse <id> <file> — teardown. Missing destroy() is not an error:
# steps whose resources are owned by ArgoCD or Crossplane have nothing of their
# own to remove, and saying so is more useful than an empty function.
run_step_reverse() {
    local id="$1" file="$2" start elapsed
    GENTIAN_CURRENT_STEP="$id"

    _load_step "$file"
    _step_banner "$id" "$file"

    if ! _has_verb destroy; then
        echo "     destroy: not defined  →  skip"
        return 0
    fi

    # check() does not gate destroy(), in any direction.
    #
    # A check answers "is this step's work complete", which on the reverse pass
    # is the wrong question: what matters is whether anything is left. The two
    # differ for every partially-torn-down step, and the reverse pass creates
    # that state deliberately — each step removes part of what the steps before
    # it tested for.
    #
    # A-03-namespaces is the case that proves it. Its check ANDs eight
    # namespaces, two of which (external-secrets, argocd) A-08 and A-09 have
    # already deleted by the time the reverse pass arrives. It therefore always
    # reports MISSING, its destroy() was always skipped, and six kernel
    # namespaces survived an uninstall that reported success. A-02 lost 422
    # provider CRDs the same way.
    #
    # Running it regardless is free: every destroy() here is built from
    # --ignore-not-found deletes, which is what made skipping look like a safe
    # optimization in the first place.
    if _has_verb check; then
        local verdict=0
        _step_verdict || verdict=$?
        if [[ "$verdict" == "${CHECK_MISSING}" ]]; then
            echo "     check: reports absent  →  destroying anyway"
        fi
    fi

    if [[ "${GENTIAN_DRY_RUN}" == "1" ]]; then
        echo "     (dry run — not destroying)"
        return 0
    fi

    start=$SECONDS
    # Teardown is best-effort by design: a half-installed cluster must still
    # uninstall to completion rather than stopping at the first absent object.
    destroy || warn "destroy() for ${id} reported errors; continuing teardown."
    elapsed=$((SECONDS - start))
    echo -e "     ${GREEN}✓${NC} ${elapsed}s"
}

# =============================================================================
# Drive
# =============================================================================

# drive_forward — install / update.
drive_forward() {
    discover_steps || return 1
    local i id file ran=0
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        id="${_STEP_IDS[$i]}"
        file="${_STEP_FILES[$i]}"
        step_selected "$id" || continue
        run_step_forward "$id" "$file"
        ran=$((ran + 1))
    done
    echo ""
    if [[ $ran -eq 0 ]]; then
        warn "No steps matched the current selection."
    fi
    # No step is current once the pass is over. Anything that fails afterwards —
    # a purge helper, a summary — was reported against whichever step happened to
    # run last, which named A-01-crossplane for a fault in purge_report_cluster_residue.
    GENTIAN_CURRENT_STEP=""
    return 0
}

# drive_reverse — uninstall. Iterates the same list backwards, so teardown
# order is a property of the step numbering rather than a second hand-kept list.
drive_reverse() {
    discover_steps || return 1
    local i id file
    for (( i = ${#_STEP_IDS[@]} - 1; i >= 0; i-- )); do
        id="${_STEP_IDS[$i]}"
        file="${_STEP_FILES[$i]}"
        step_selected "$id" || continue
        run_step_reverse "$id" "$file"
    done
    echo ""
    # No step is current once the pass is over. Anything that fails afterwards —
    # a purge helper, a summary — was reported against whichever step happened to
    # run last, which named A-01-crossplane for a fault in purge_report_cluster_residue.
    GENTIAN_CURRENT_STEP=""
    return 0
}

# drive_explain — the contract table. No cluster access, so this works with no
# kubeconfig and answers "what will this do to my cluster" before anything runs.
drive_explain() {
    discover_steps || return 1
    local i id file
    local last=""
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        id="${_STEP_IDS[$i]}"
        file="${_STEP_FILES[$i]}"
        step_selected "$id" || continue
        local ph; ph="$(step_header "$file" phase)"
        if [[ "${ph}" != "${last}" ]]; then
            last="${ph}"
            printf '\n%b%s%b\n' "${CYAN}" "${ph}" "${NC}"
        fi
        printf '  %-4s %-26s %s\n' \
            "$(step_number_of "$id")" "$(step_label_of "$id")" "$(step_header "$file" provides)"
    done
    echo ""
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        id="${_STEP_IDS[$i]}"
        file="${_STEP_FILES[$i]}"
        step_selected "$id" || continue
        local mutates
        mutates="$(step_header "$file" mutates)"
        [[ -n "$mutates" ]] && printf '  %-26s mutates: %s\n' "$(step_label_of "$id")" "$mutates"
    done
    echo ""
    return 0
}

# drive_status — run every check() and report, mutating nothing. The read-only
# answer to "where did this install get to".
drive_status() {
    # Before any check runs: the same configuration the install would resolve,
    # or every stage-scoped and cluster-scoped check answers about a different
    # cluster than the one in front of it.
    load_status_context
    # A repository kept in the cluster is named in-cluster in install.env, and
    # the checkout's origin is its address: resolved first, as a validation
    # resolves it, or the two never compare equal. Read-only: check.
    resolve_in_cluster_deployments_repo check || exit 1
    # And of the cluster in front of it: a report that holds one cluster's
    # definition against another cluster is a wrong answer that looks like a
    # right one (cluster-identity.sh). Read-only, so it reports and stops.
    if ! gentian_check_deployments_checkout || ! gentian_check_one_cluster; then
        exit 1
    fi
    discover_steps || return 1
    local i id file state verdict
    echo ""
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        id="${_STEP_IDS[$i]}"
        file="${_STEP_FILES[$i]}"
        step_selected "$id" || continue
        _load_step "$file"
        verdict=0
        _step_verdict || verdict=$?
        case "$verdict" in
            # Green is a claim about the cluster: this was asked, and verified.
            "${CHECK_SATISFIED}") state="${GREEN}satisfied${NC}" ;;
            "${CHECK_UNDEFINED}") state="${YELLOW}undefined${NC}" ;;
            # Not a fault: the step reports no state because it has none to
            # report, and red would say something is wrong with the cluster.
            "${CHECK_ALWAYS}")    state="${YELLOW}always${NC}" ;;
            *)                    state="${RED}missing${NC}" ;;
        esac
        printf '  [%s] %-26s %b\n' "$(step_number_of "$id")" "$(step_label_of "$id")" "$state"
    done
    echo ""

    # A step table answers "what has run". These answer "and what is still
    # lying around because of it" — the kit E-03 wrote is the one artifact of
    # an install that is dangerous to leave where it landed, and --status is
    # where an operator looks to find out whether anything is outstanding.
    report_recovery_kit_left_behind
    # The CLI is not a step, so no row above can report it, and it is the tool
    # every tenant is created with. A copy that is not this checkout's runs
    # without complaint and does something slightly different.
    report_gentian_cli_state
    return 0
}

# _forward_run_fully_satisfied — every step's real state, ignoring THIS run's
# own scoping (--step/--only/--from/--until/--skip/--phase).
#
# A scoped run finishing without error only means the step(s) it touched are
# done — everything else is exactly where it was before. install.sh's own
# "Bootstrap complete" banner used to fire on that alone, which is how a
# single `./install.sh --step A-02` once printed portal credentials and a
# green "Gentian OS infra bootstrap complete" over a Cluster XR that was still
# Ready=False, four other XRs Ready=unknown, and handover explicitly not
# finished. This re-checks every step's real check() verdict regardless of
# what the run was scoped to, rather than trusting "the driver did not exit"
# as proof of a finished cluster. undefined/always are legitimate
# non-blocking states (no OIDC configured for this cluster, no persistent
# state to check) and do not count as outstanding — only a real CHECK_MISSING
# does. Populates _MISSING_STEP_IDS; returns 0 only if it ends up empty.
_forward_run_fully_satisfied() {
    _MISSING_STEP_IDS=()
    load_status_context
    discover_steps || return 1
    local i id file verdict
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        id="${_STEP_IDS[$i]}"
        file="${_STEP_FILES[$i]}"
        _load_step "$file"
        verdict=0
        _step_verdict || verdict=$?
        [[ "${verdict}" == "${CHECK_MISSING}" ]] && _MISSING_STEP_IDS+=("${id}")
    done
    [[ ${#_MISSING_STEP_IDS[@]} -eq 0 ]]
}

# =============================================================================
# Contract validation — used by CI and by `--validate`
# =============================================================================

# validate_steps — every step must declare `step:` and `provides:` and define
# apply(). Enforced in CI so a new step cannot skip the contract.
validate_steps() {
    discover_steps || return 1
    local i id file rc=0 declared
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        id="${_STEP_IDS[$i]}"
        file="${_STEP_FILES[$i]}"

        declared="$(step_header "$file" step)"
        if [[ "$declared" != "$id" ]]; then
            error "${id}: header 'step: ${declared}' does not match filename"
            rc=1
        fi
        if [[ -z "$(step_header "$file" provides)" ]]; then
            error "${id}: missing 'provides:' header"
            rc=1
        fi
        if [[ -z "$(step_header "$file" phase)" ]]; then
            error "${id}: missing 'phase:' header"
            rc=1
        fi
        _load_step "$file"
        if ! _has_verb apply; then
            error "${id}: no apply() defined"
            rc=1
        fi
        # A step with nothing persistent to test for says so in its header:
        #
        #   # check: none — prewarming leaves no artifact to test for
        #
        # All three steps that lack a check() already explained themselves in a
        # prose comment, and were warned about on every single run anyway. A
        # warning that fires on a documented, deliberate condition is noise, and
        # noise is what teaches people to skim warnings. Declaring it moves the
        # reason somewhere both a reader and this loop can see.
        declared="$(step_header "$file" check)"
        if ! _has_verb check; then
            if [[ -z "${declared}" ]]; then
                warn "${id}: no check() and no 'check:' header — cannot be skipped on re-run or dry-run"
            elif [[ "${declared}" != none* ]]; then
                error "${id}: 'check: ${declared}' but no check() is defined"
                rc=1
            fi
        elif [[ "${declared}" == none* ]]; then
            error "${id}: declares 'check: none' but defines a check()"
            rc=1
        fi
    done

    validate_pins || rc=1
    validate_step_calls || rc=1

    [[ $rc -eq 0 ]] && success "Step contracts valid (${#_STEP_IDS[@]} steps)."
    return $rc
}

# _step_shell_lines <file> — the file with heredoc bodies removed, so only
# actual shell is scanned. Steps legitimately embed YAML this way.
_step_shell_lines() {
    awk '
        # Inside a heredoc: emit nothing until the terminator.
        inhd {
            line = $0
            sub(/^[ \t]+/, "", line)
            if (line == delim) inhd = 0
            next
        }
        # Opening delimiter, quoted or not, with or without the <<- dash form.
        match($0, /<<-?[ ]*[\047"]?[A-Za-z_][A-Za-z0-9_]*[\047"]?/) {
            d = substr($0, RSTART, RLENGTH)
            gsub(/^<<-?[ ]*|[\047"]/, "", d)
            delim = d
            inhd = 1
        }
        { print }
    ' "$1"
}

# validate_step_calls — every library function a step calls must be defined.
#
# This exists because it was NOT caught once: when install.sh became a driver
# and uninstall.sh was deleted, the bodies those steps called went with them.
# Every contract still validated and shellcheck stayed clean, because nothing
# checked that a step's apply() could actually resolve what it invokes. The
# break would only have surfaced as a "command not found" partway through a real
# install, against a real cluster.
#
# Functions a step pulls in by sourcing a file inside apply() are resolved by
# sourcing the same files here first.
validate_step_calls() {
    local file fn rc=0 src

    # Anything a step sources at apply() time, loaded up front so its functions
    # are visible to the check.
    # shellcheck disable=SC2016  # the pattern matches a literal ${SCRIPT_DIR}
    while IFS= read -r src; do
        [[ -n "${src}" && -f "${SCRIPT_DIR}/${src}" ]] || continue
        # shellcheck source=/dev/null
        source "${SCRIPT_DIR}/${src}" >/dev/null 2>&1 || true
    done < <({ grep -ho 'source "\${SCRIPT_DIR}/[^"]*"' "${GENTIAN_STEPS_DIR}"/*.sh 2>/dev/null || true; } |
             sed 's|source "\${SCRIPT_DIR}/||; s|"$||' | sort -u)

    # install.sh's own prepare_run is checked too. Leaving it out is how
    # scaffold_cluster_deployment survived as a call to a function that no
    # longer existed: every step validated, and the one place the driver calls
    # library code directly was the one place nothing looked.
    local self_defined
    self_defined=" $(grep -oE '^[a-z_][a-z0-9_]*\(\)' "${SCRIPT_DIR}/install.sh" 2>/dev/null |
                     tr -d '()' | tr '\n' ' ')"

    for file in "${SCRIPT_DIR}/install.sh" "${_STEP_FILES[@]}"; do
        # Calls at the top of a verb body: four-space indent, bare command.
        while IFS= read -r fn; do
            [[ -n "${fn}" ]] || continue
            # Shell keywords, not calls. 'esac' is quoted because an unquoted
            # one inside a pattern list ends the case statement instead of
            # matching — the pattern silently stops covering everything after it.
            case "${fn}" in
                local|return|echo|export|source|if|fi|then|else|elif|for|while|do|done|case|'esac'|break|continue|exit)
                    continue ;;
            esac
            # Commands the installer provisions for itself, which are therefore
            # absent when this lint runs on a bare machine.
            #
            # `bao` is the one that matters: install.sh downloads the OpenBao CLI
            # to ~/.local/bin at startup, so every step may call it, but a CI
            # runner has never seen it. Without this the check reported
            #
            #   D-07-openbao-oidc-config: calls 'bao', which is not defined or
            #   on PATH
            #
            # and failed every commit on the branch — including commits that
            # touched nothing near it — while passing on any developer machine
            # that had run the installer once. A lint whose result depends on
            # whether you happen to have installed the product is worse than no
            # lint, because it goes red for everyone and right for no reason.
            case "${fn}" in
                bao) continue ;;
            esac
            # A real external command is fine; only unresolvable names matter.
            command -v "${fn}" >/dev/null 2>&1 && continue
            declare -F "${fn}" >/dev/null 2>&1 && continue
            # Defined in install.sh itself, so it resolves at run time there.
            [[ "${self_defined}" == *" ${fn} "* ]] && continue
            error "$(step_id_of "${file}"): calls '${fn}', which is not defined or on PATH"
            rc=1
            # Heredoc bodies are stripped first: a step that applies YAML inline
            # has `    phase: bootstrap` at the same indent as a call, and the
            # lint would read "phase" as an undefined function. The trailing '='
            # is captured so assignments drop out too — `    claim="$(...)"` is a
            # local variable, not a call.
        done < <(_step_shell_lines "${file}" |
                 grep -oE '^ {4}[a-z_][a-z0-9_]*=?' | grep -v '=$' | tr -d ' ' | sort -u)
    done
    return $rc
}

# validate_pins — every `# pins:` names a component in versions.yaml, and every
# component in versions.yaml is claimed by a step.
#
# The second half is the one that matters: versions.yaml is the mirror inventory
# for an air-gapped install, and an unclaimed entry means either a component the
# installer no longer pulls (so a mirror wastes effort on it) or, worse, a pin
# that silently stopped being read while the installer went on pulling something
# unpinned.
validate_pins() {
    local i file rc=0 c claimed=" " comp
    for (( i = 0; i < ${#_STEP_IDS[@]}; i++ )); do
        file="${_STEP_FILES[$i]}"
        # A step may pull more than one pinned component: `# pins: a b`.
        for c in $(step_header "$file" pins); do
            if ! yq_get ".\"${c}\"" "${GENTIAN_VERSIONS_FILE}" >/dev/null 2>&1; then
                error "$(step_id_of "$file"): pins '${c}', which is not in versions.yaml"
                rc=1
            fi
            claimed+="${c} "
        done
    done

    # The inventory is shared by every step set (scripts/steps*/): a pin only
    # the other layout pulls is claimed, not stale.
    local other
    for other in "${SCRIPT_DIR}"/scripts/steps*/[A-Z]-[0-9][0-9]-*.sh; do
        [[ -f "${other}" ]] || continue
        for c in $(step_header "${other}" pins); do claimed+="${c} "; done
    done

    while IFS= read -r comp; do
        [[ -n "$comp" ]] || continue
        if [[ "${claimed}" != *" ${comp} "* ]]; then
            error "versions.yaml pins '${comp}', which no step claims with '# pins:'"
            rc=1
        fi
    done < <(gentian_pin_components)

    return $rc
}
