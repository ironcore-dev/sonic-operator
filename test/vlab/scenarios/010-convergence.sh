#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: convergence.
#
# Every lab Switch converges: the manager reaches the agent on the SONiC VM
# over mutual TLS, reports device facts and ports in Switch status, and adopts
# the switch's interfaces as SwitchInterface objects. The reported facts are
# compared with what the switch itself says over SSH, because a Switch is
# Ready as soon as it is accepted, also when its agent cannot be reached.
#
# Migration step 1 extends this scenario: convergence through SwitchConfig,
# with appliedGeneration matching the compiled generation and per-source
# Compiled and Applied conditions set.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

# switch_field SWITCH JSONPATH
switch_field() {
  kubectl get switch "$1" -o jsonpath="$2" 2>/dev/null
}

adopted_interfaces() {
  kubectl get switchinterfaces \
    -o jsonpath="{range .items[?(@.spec.switchRef.name==\"$1\")]}{.metadata.name}{\"\\n\"}{end}" 2>/dev/null |
    grep -c .
}

# switch_converged SWITCH succeeds once the agent-reported status is complete.
switch_converged() {
  local sw="$1"
  [[ "$(switch_field "${sw}" '{.status.state}')" == "Ready" &&
    -n "$(switch_field "${sw}" '{.status.firmwareVersion}')" &&
    -n "$(switch_field "${sw}" '{.status.macAddress}')" &&
    -n "$(switch_field "${sw}" '{.status.sku}')" &&
    -n "$(switch_field "${sw}" '{.status.ports[0].name}')" ]] &&
    (($(adopted_interfaces "${sw}") > 0))
}

# check_against_device SWITCH compares Switch status with the device.
check_against_device() {
  local sw="$1" ip dev_mac dev_sku dev_ports dev_versions st_fw st_mac st_sku st_ports st_ifaces
  ip="$(switch_field "${sw}" '{.spec.management.host}')"
  dev_mac="$(vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB HGET 'DEVICE_METADATA|localhost' mac")"
  dev_sku="$(vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB HGET 'DEVICE_METADATA|localhost' hwsku")"
  dev_ports="$(vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB KEYS 'PORT|*'" | grep -c .)"
  # The agent reports sonic_os_version, or build_version when that is unset.
  dev_versions="$(vlab::ssh "${ip}" "grep -E '^(sonic_os_version|build_version):' /etc/sonic/sonic_version.yml" | sed -E "s/^[a-z_]+: *//; s/['\"]//g")"
  st_fw="$(switch_field "${sw}" '{.status.firmwareVersion}')"
  st_mac="$(switch_field "${sw}" '{.status.macAddress}')"
  st_sku="$(switch_field "${sw}" '{.status.sku}')"
  st_ports="$(switch_field "${sw}" '{range .status.ports[*]}{.name}{"\n"}{end}' | grep -c .)"
  st_ifaces="$(adopted_interfaces "${sw}")"

  vlab::log "${sw} (${ip}): firmware ${st_fw}, mac ${st_mac}, sku ${st_sku}, ${st_ports} ports, ${st_ifaces} SwitchInterfaces; device: versions $(tr '\n' ' ' <<<"${dev_versions}")mac ${dev_mac}, sku ${dev_sku}, ${dev_ports} ports"

  local ok=0
  if [[ "${st_mac,,}" != "${dev_mac,,}" ]]; then
    vlab::log "${sw}: status MAC ${st_mac} differs from device MAC ${dev_mac}"
    ok=1
  fi
  if ! grep -qxF -- "${st_fw}" <<<"${dev_versions}"; then
    vlab::log "${sw}: status firmware ${st_fw} is not a version from the device's sonic_version.yml"
    ok=1
  fi
  if [[ "${st_sku}" != "${dev_sku}" ]]; then
    vlab::log "${sw}: status SKU ${st_sku} differs from device SKU ${dev_sku}"
    ok=1
  fi
  if ((st_ports != dev_ports)); then
    vlab::log "${sw}: status lists ${st_ports} ports, device has ${dev_ports}"
    ok=1
  fi
  if ((st_ifaces < dev_ports)); then
    vlab::log "${sw}: only ${st_ifaces} SwitchInterfaces for ${dev_ports} device ports"
    ok=1
  fi
  return "${ok}"
}

mapfile -t switches < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found (label ${VLAB_SWITCH_LABEL})"

rc=0
for sw in "${switches[@]}"; do
  vlab::log "waiting for ${sw} to converge"
  if vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 10 "${sw} to converge" switch_converged "${sw}" &&
    check_against_device "${sw}"; then
    vlab::log "${sw}: converged"
  else
    kubectl get switch "${sw}" -o yaml >&2 || true
    rc=1
  fi
done

# A converged Switch must stay converged through further reconciles, and the
# manager must keep reaching the agents.
if ((rc == 0)); then
  vlab::log "checking that the switches stay converged through one requeue period"
  since="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  sleep 75 # one full requeue period of the Switch reconciler (60s) plus slack
  for sw in "${switches[@]}"; do
    if ! switch_converged "${sw}"; then
      vlab::log "${sw}: no longer converged"
      kubectl get switch "${sw}" -o yaml >&2 || true
      rc=1
    fi
  done
  if grep -q 'Switch agent is unavailable' "${VLAB_MANAGER_LOG}"; then
    unavailable="$(grep 'Switch agent is unavailable' "${VLAB_MANAGER_LOG}" | awk -v s="${since}" '$0 >= s' | head -n 5)"
    if [[ -n "${unavailable}" ]]; then
      vlab::log "the manager could not reach an agent after ${since}:"
      printf '%s\n' "${unavailable}" >&2
      rc=1
    fi
  fi
fi

kubectl get switches -o wide
exit "${rc}"
