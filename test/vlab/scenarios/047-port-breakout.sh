#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: port breakout is not available from the published agent image.
#
# Breakout is not delivered through the SwitchConfig (see "Not delivered
# through SwitchConfig" in docs/usage/breakout.md): the lab's SONiC-VS
# platform (x86_64-kvm_x86_64-r0, HwSKU Force10-S6000) has no platform.json
# and no BREAKOUT_CFG, so no breakout mode exists to change, and the agent
# breakout path runs python3 and the config CLI, which the distroless agent
# image does not contain.
#
# What runs here: a SwitchPortBreakout in Observe policy on a lab port is
# reported as not observable, with a message that names what is missing, and
# neither CONFIG_DB nor the saved configuration changes.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

mapfile -t switches < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found (label ${VLAB_SWITCH_LABEL})"
sw="${switches[0]}"
for s in "${switches[@]}"; do
  if [[ "${s}" == *leaf* ]]; then
    sw="${s}"
    break
  fi
done
ip="$(kubectl get switch "${sw}" -o jsonpath='{.spec.management.host}')"
[[ -n "${ip}" ]] || vlab::die "${sw}: no management host"
image="$(vlab::ssh "${ip}" "docker inspect -f '{{.Config.Image}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r')"
if vlab::ssh "${ip}" "docker exec ${VLAB_AGENT_CONTAINER} python3 -c 1" >/dev/null 2>&1; then
  vlab::skip "the agent image ${image} on ${sw} contains python3; this scenario covers the published distroless image"
fi

cdb() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" | tr -d '\r'; }
layout() { cdb KEYS "'PORT|*'" | sort -V; cdb KEYS "'BREAKOUT_CFG|*'" | sort -V; }
message() { kubectl get switchportbreakout "${name}" -o jsonpath='{.status.message}' 2>/dev/null || true; }
reported() { grep -q 'python3' <<<"$(message)"; }

name=""
cleanup() {
  set +e
  [[ -z "${name}" ]] || kubectl delete switchportbreakout "${name}" --ignore-not-found --wait=false >/dev/null 2>&1
}
trap cleanup EXIT

port="$(cdb KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -1)"
[[ -n "${port}" ]] || vlab::die "${sw}: no front-panel port"
platform="$(cdb HGET "'DEVICE_METADATA|localhost'" platform)"
hwsku="$(cdb HGET "'DEVICE_METADATA|localhost'" hwsku)"
if vlab::ssh "${ip}" "test -e /usr/share/sonic/device/${platform}/platform.json"; then
  vlab::log "${sw}: ${platform} has a platform.json"
else
  vlab::log "${sw}: ${platform} (${hwsku}) has no platform.json: SONiC itself offers no breakout mode here"
fi
[[ -z "$(cdb KEYS "'BREAKOUT_CFG|*'")" ]] && vlab::log "${sw}: CONFIG_DB has no BREAKOUT_CFG"
before="$(layout)"
saved="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved}" ]] || vlab::die "${sw}: cannot read the saved configuration"

name="vlab-breakout-$(tr '[:upper:]' '[:lower:]' <<<"${port}")-${sw}"
kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchPortBreakout
metadata:
  name: ${name}
spec:
  switchRef:
    name: ${sw}
  port: ${port}
  mode: 1x40G
  managementPolicy: Observe
EOF
vlab::wait_for 180 5 "the breakout of ${port} to report what is missing" reported || {
  kubectl get switchportbreakout "${name}" -o yaml >&2 || true
  vlab::die "${name}: no report that python3 is missing: $(message)"
}
vlab::log "${name}: $(message)"
[[ "$(layout)" == "${before}" ]] || vlab::die "observing the breakout of ${port} changed the port layout"
vlab::check_saved_config "${ip}" "${saved}" || vlab::die "observing the breakout of ${port} changed the saved configuration"
vlab::log "${sw}: breakout of ${port} reported as unavailable from ${image}; nothing changed"
