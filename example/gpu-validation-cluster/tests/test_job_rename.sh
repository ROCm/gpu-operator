#!/bin/bash
# Every phase renames its Job template with sed before `kubectl apply`,
# then polls the new name. If the pattern does not match the shipped
# template, the rename is a silent no-op and the phase waits for a Job
# that does not exist. These tests apply each rename expression from
# cluster-validation-config.yaml to the real template in
# cluster-validation-job.yaml.

set -uo pipefail

TEST_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
CONFIG_DIR=$(cd -- "${TEST_DIR}/../configs" && pwd)
CONFIGMAP="${CONFIG_DIR}/cluster-validation-config.yaml"
JOB_YAML="${CONFIG_DIR}/cluster-validation-job.yaml"

# shellcheck source=./lib/assert.sh
source "${TEST_DIR}/lib/assert.sh"

echo "================================================================"
echo "  test_job_rename.sh"
echo "================================================================"

# Prints a template as Kubernetes mounts it, without the block indent.
# (extract_configmap_data does not accept keys that contain dots.)
extract_template() {
    awk -v head="  $1: |" '
        $0 == head { on = 1; next }
        on && /^ ? ? ?[^ ]/ { exit }
        on { print substr($0, 5) }
    ' "$JOB_YAML"
}

# assert_renamed <template-key> <old-name> <sed-expression>
assert_renamed() {
    local key="$1" old="$2" expr="$3" template names
    template=$(extract_template "$key")
    if [[ -z "$template" || -z "$expr" ]]; then
        _assert_fail "missing template (${key}) or rename expression for ${old}"
        return
    fi
    # metadata.name is the only `name:` at two-space indent.
    names=$(sed "$expr" <<<"$template" | grep -E '^ {1,2}name: ')
    assert_equals "  name: renamed" "$names"
}

# Phases 1, 2, 3 and 5 use an inline s/<pattern>/<replacement>/.
while read -r phase old key; do
    it "phase ${phase}: ${old} is renamed" && {
        # shellcheck disable=SC2016
        expr=$(grep -oE "s/\^ +name: ${old}/ +name: \\$\{(job_name|new_job)\}/" "$CONFIGMAP" \
            | sed -E 's/\$\{[a-z_]+\}/renamed/')
        assert_renamed "$key" "$old" "$expr"
    }
done <<'EOF'
1 cluster-validation-test-runner-job cluster-validation-test-runner-job-config.yaml
2 cluster-validation-phase2-job cluster-validation-phase2-job-config.yaml
3 cluster-validation-phase3-job cluster-validation-phase3-job-config.yaml
5 cluster-validation-mpi-job cluster-validation-mpijob-config.yaml
EOF

# Phase 4 builds the expression from a pattern variable per role.
for role in server client; do
    it "phase 4: cluster-validation-phase4-${role}-job is renamed" && {
        pattern=$(sed -nE "s/^ *local name_re_${role}='(.*)'$/\1/p" "$CONFIGMAP")
        replacement=$(sed -nE "s/^ *rename_expr=\"s\|\\$\{name_re_${role}\}\|( *name: )\\$\{job_name\}\|\"$/\1renamed/p" "$CONFIGMAP")
        assert_renamed "cluster-validation-phase4-${role}-job-config.yaml" \
            "cluster-validation-phase4-${role}-job" "s|${pattern}|${replacement}|"
    }
done

assert_summary
