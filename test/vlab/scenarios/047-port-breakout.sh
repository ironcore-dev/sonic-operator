#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: port breakout from the published agent image, with no program on
# the switch.
#
# The agent computes the PORT entries from the platform's platform.json and
# hwsku.json (mounted read-only from /usr/share/sonic/device) and writes
# CONFIG_DB itself; it runs neither python3 nor the config CLI. The lab's
# SONiC-VS platform (x86_64-kvm_x86_64-r0, HwSKU Force10-S6000) ships no
# platform.json and no BREAKOUT_CFG, so the scenario installs both for one
# port, in the format of sonic-buildimage's platform/vs/docker-sonic-vs
# files, and removes them at the end.
#
# 1. Observation reports the current mode and the platform's modes.
# 2. A split of a routed port (an INTERFACE IP, BGP neighbours on all ports,
#    a loopback, and a default PORT_QOS_MAP row on every port) is refused,
#    naming the port's INTERFACE entries only: BGP_NEIGHBOR,
#    LOOPBACK_INTERFACE and the default QoS rows do not block
#    (https://github.com/kubermatic-labs/sonic-operator/issues/157). An
#    entry that names the port by its short sub-interface form (Eth<n>.10)
#    blocks too (https://github.com/kubermatic-labs/sonic-operator/issues/190).
#    Nothing changes.
# 3. With the port's IP removed and released by orchagent (the agent does not
#    start while orchagent holds a router interface on the port), the agent
#    is killed after it deleted the old PORT entry and before it added the
#    new ones (swss is paused meanwhile, so the agent waits for orchagent). Restarted, the agent restores the
#    previous layout when it starts and reports the rollback; the same
#    request is not attempted again.
# 3b. While COUNTERS_DB has no OID for the port, a changed request waits,
#    naming the port; nothing changes
#    (https://github.com/kubermatic-labs/sonic-operator/issues/195).
# 4. A changed request splits the port; the default QoS row is created for
#    every new port and the saved configuration holds the new layout.
# 5. The agent wrote the PORT entries `config interface breakout` writes for
#    the same mode, as the switch's portconfig.get_child_ports computes them
#    (config/main.py writes these).
# 6. A merge restores the parent port.
# 7. `config interface breakout` itself writes the same PORT entries (alias,
#    lanes, speed, index, subport, fec) for the same mode, and merges back.
#    A port it leaves without a host interface (SONiC-VS) is only logged.
#
# It picks a port whose VM NIC exists, and fails when a transition leaves
# a port of the parent without a host interface; only the cleanup restarts
# swss for that.
#
# Needs the manager with --allow-breakout and the agent with a write ceiling;
# the scenario restarts the agent with breakout added to it, a breakout
# journal, and the platform files mounted, and with its own flags at the end.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

grep -q -- '--allow-breakout' <<<"${VLAB_MANAGER_ARGS}" && grep -q -- '--observe-only=false' <<<"${VLAB_MANAGER_ARGS}" ||
  vlab::skip "needs VLAB_MANAGER_ARGS with --observe-only=false --allow-breakout"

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
# The agent's own flags, without the ones restart_agent always passes.
mapfile -t container_args < <(vlab::ssh "${ip}" "docker inspect -f '{{range .Args}}{{println .}}{{end}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r' | sed '/^$/d')
agent_args=()
for ((i = 0; i < ${#container_args[@]}; i++)); do
  case "${container_args[i]}" in
  -port | -bind-address | -tls-cert-file | -tls-key-file | -tls-client-ca-file) i=$((i + 1)) ;;
  *) agent_args+=("${container_args[i]}") ;;
  esac
done
journal=/var/lib/sonic-operator-breakout
breakout_args=()
for a in "${agent_args[@]}"; do
  case "${a}" in
  -write-ceiling=*breakout* | --write-ceiling=*breakout*) breakout_args+=("${a}") ;;
  -write-ceiling=* | --write-ceiling=*) breakout_args+=("${a},breakout") ;;
  *) breakout_args+=("${a}") ;;
  esac
done
grep -q -- 'write-ceiling=' <<<"${breakout_args[*]}" || vlab::skip "the agent on ${sw} runs without -write-ceiling"
breakout_args+=(-breakout-journal-dir "${journal}")

# restart_agent ARGS... restarts the agent on the switch with other flags,
# with the mounts and fixed flags of redeploy_agent.sh, the platform files
# and the breakout journal.
restart_agent() {
  vlab::ssh "${ip}" "bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${image}" "${journal}" "$@")" <<'EOF'
set -eu
name="$1" image="$2" journal="$3"
shift 3
tls=/etc/sonic-operator-agent-lab
sudo install -d -m 0700 -o root -g root "${journal}"
# Host units: their directory and the host files of the host write path,
# as in redeploy_agent.sh.
units=""
case " $* " in
*" -host-unit-dir "* | *" --host-unit-dir "*)
  for m in /var/lib/sonic-operator-host-units:rw /etc/chrony:rw /etc/network:rw /etc/systemd/system/interfaces-config.service.d:rw \
    /usr/share/sonic/templates:ro /usr/bin/chrony-config.sh:ro /usr/local/sbin/chronyd-starter.sh:ro /usr/sbin/chronyd:ro /usr/bin/interfaces-config.sh:ro; do
    if [ -e "${m%:*}" ]; then units="${units} -v ${m%:*}:${m}"; fi
  done
  ;;
esac
docker rm -f "${name}" >/dev/null
# shellcheck disable=SC2086 # units is a list of mount flags
docker run -d --user 0 ${units} --name "${name}" --entrypoint /switch-agent-server --network host --restart unless-stopped \
  -v /var/run/dbus:/var/run/dbus:rw -v /etc/sonic:/etc/sonic:ro -v /usr/share/sonic/device:/usr/share/sonic/device:ro -v "${tls}:${tls}:ro" \
  -v /var/lib/sonic-operator-network:/var/lib/sonic-operator-network:rw \
  -v /var/lib/sonic-operator-txn:/var/lib/sonic-operator-txn:rw \
  -v /var/lib/sonic-operator-host-journal:/var/lib/sonic-operator-host-journal:rw \
  -v /var/lib/sonic-operator:/var/lib/sonic-operator:rw \
  -v "${journal}:${journal}:rw" \
  "${image}" -port 57400 -bind-address 0.0.0.0 \
  -tls-cert-file "${tls}/server.crt" -tls-key-file "${tls}/server.key" -tls-client-ca-file "${tls}/ca.crt" \
  "$@" >/dev/null
sleep 3
[ "$(docker inspect -f '{{.State.Running}}' "${name}")" = true ] || { docker logs --tail 20 "${name}"; exit 1; }
EOF
  vlab::wait_for 60 2 "the agent on ${sw}" vlab::agent_tls_ok "${ip}" || {
    vlab::ssh "${ip}" "docker ps -a --filter name=${VLAB_AGENT_CONTAINER}; docker logs --tail 40 ${VLAB_AGENT_CONTAINER}" >&2 || true
    vlab::die "the agent on ${sw} did not come back"
  }
}

# recovery_journal [DIR] names the breakout journal in the host recovery
# configuration (none without DIR): the agent refuses to start when the
# configuration does not name exactly its journals.
recovery_journal() {
  vlab::ssh "${ip}" "sudo python3 - ${1:-}" <<'EOF'
import json, os, sys
path = "/etc/sonic/sonic-operator-host-recovery.json"
if not os.path.exists(path):
    sys.exit(0)
cfg = json.load(open(path))
if len(sys.argv) > 1:
    cfg["breakoutJournalDir"] = sys.argv[1]
else:
    cfg.pop("breakoutJournalDir", None)
tmp = path + ".tmp"
with open(os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w") as f:
    json.dump(cfg, f, separators=(",", ":"))
os.replace(tmp, path)
EOF
}

cdb() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" | tr -d '\r'; }
db() { vlab::ssh "${ip}" "sonic-db-cli $*" | tr -d '\r'; }
field() { kubectl get switchportbreakout "${name}" -o jsonpath="$1" 2>/dev/null || true; }
message() { field '{.status.message}'; }
ready() { [[ "$(field '{.status.conditions[?(@.type=="Ready")].status}')" == True && "$(field '{.status.mode}')" == "$1" ]]; }
says() { grep -qF -- "$1" <<<"$(message)"; }
dump() {
  kubectl get switchportbreakout "${name}" -o yaml >&2 || true
  vlab::ssh "${ip}" "docker logs --tail 40 ${VLAB_AGENT_CONTAINER} 2>&1 | grep -v GetInterface" >&2 || true
  ports
  # What swss logged about the ports of the parent.
  vlab::ssh "${ip}" "sudo grep -hE '$(IFS='|'; echo "${children[*]}")' /var/log/syslog /var/log/swss/*.log 2>/dev/null | grep -iE 'orchagent|portmgrd|portsyncd|syncd|buffermgrd' | grep -vE 'COUNTERS_[A-Z]+_NAME_MAP|does not support' | tail -80" >&2 || true
  # Why orchagent keeps a port it was asked to remove.
  vlab::ssh "${ip}" "sudo grep -hiE 'remov|ref.?count|in use' /var/log/syslog 2>/dev/null | grep -iE 'orchagent|syncd' | tail -40" >&2 || true
}
# ports logs where each port of the parent is: CONFIG_DB, APPL_DB, STATE_DB,
# its OID, the ASIC_DB port object and the kernel netdev.
ports() {
  vlab::ssh "${ip}" "bash -s -- $(printf '%q ' "${children[@]}")" >&2 <<'EOF' || true
for p in "$@"; do
  oid=$(sonic-db-cli COUNTERS_DB HGET COUNTERS_PORT_NAME_MAP "$p")
  echo "$(date +%T) $p config=$(sonic-db-cli CONFIG_DB EXISTS "PORT|$p") appl=$(sonic-db-cli APPL_DB EXISTS "PORT_TABLE:$p") state=$(sonic-db-cli STATE_DB HGET "PORT_TABLE|$p" state) oid=${oid} asic=$(sonic-db-cli ASIC_DB EXISTS "ASIC_STATE:SAI_OBJECT_TYPE_PORT:${oid}") kernel=$(ip link show "$p" >/dev/null 2>&1 && echo 1 || echo 0)"
done
EOF
}
# rows NAME... prints the PORT entries of the names, one field per line.
rows() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "$@")" <<'EOF'
import sys
from swsscommon.swsscommon import ConfigDBConnector
c = ConfigDBConnector()
c.connect()
for name in sys.argv[1:]:
    for k, v in sorted(c.get_entry("PORT", name).items()):
        print(name, k, v)
EOF
}
# saved_layout MODE PORT [CHILD...] succeeds when config_db.json has the
# breakout mode MODE and exactly the given ports of the parent.
saved_layout() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "$@" "${children[@]}")" <<'EOF'
import json, sys
mode, want, names = sys.argv[1], sys.argv[2:-4], sys.argv[-4:]
d = json.load(open("/etc/sonic/config_db.json"))
have = sorted(n for n in names if n in d.get("PORT", {}))
got = d.get("BREAKOUT_CFG", {}).get(names[0], {}).get("brkout_mode", "")
print("saved:", got or "no BREAKOUT_CFG", have)
sys.exit(0 if have == sorted(want) and (got == mode or (got == "" and len(want) == 1)) else 1)
EOF
}
# native ROWS keeps the fields the platform defines.
native() { grep -E ' (alias|lanes|speed|index|subport|fec) ' <<<"$1" || true; }
# cli_rows MODE prints, in the format of rows, the PORT entries that
# `config interface breakout` writes for MODE: config/main.py takes them
# from portconfig.get_child_ports with the platform.json of the switch.
cli_rows() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "${dev}/platform.json" "${port}" "$1")" <<'EOF'
import sys
from portconfig import get_child_ports
platform_json, port, mode = sys.argv[1:4]
for name, fields in sorted(get_child_ports(port, mode, platform_json).items()):
    for k, v in sorted(fields.items()):
        print(name, k, v)
EOF
}
# hostif_failures prints the syslog lines in which orchagent created no
# host interface for a port of the parent.
hostif_failures() {
  vlab::ssh "${ip}" "sudo grep -hE 'Failed to create host interface for port ($(IFS='|'; echo "${children[*]}"))\$' /var/log/syslog" | tr -d '\r' || true
}
failure_count() { hostif_failures | wc -l | tr -d " "; }
# hostifs_created fails the scenario when orchagent could not create the
# host interface of a port of the parent since the last check (heal_mark
# counts the failures seen). The scenario picks a port whose VM NIC exists,
# so after a transition this means a port was added while its old netdev
# was still there, which the agent's removal wait must prevent.
hostifs_created() {
  local hit
  hit="$(hostif_failures | tail -n +"$((heal_mark + 1))")"
  heal_mark="$(failure_count)"
  [[ -z "${hit}" ]] || {
    dump
    vlab::die "$1 left a port of ${port} without a host interface:"$'\n'"${hit}"
  }
}
# heal_vs restarts swss in the cleanup when a port of the parent has no host
# interface, since orchagent would abort when it removes that port.
heal_vs() {
  local hit
  hit="$(hostif_failures | tail -n +"$((heal_mark + 1))")"
  heal_mark="$(failure_count)"
  [[ -n "${hit}" ]] || return 0
  vlab::log "${sw}: SONiC-VS created no host interface for a port of ${port}; restarting swss:"$'\n'"${hit}"
  vlab::ssh "${ip}" "sudo systemctl restart swss" >/dev/null
  vlab::wait_for 420 10 "swss on ${sw} to bring the ports of ${port} back" ports_up || {
    dump
    vlab::die "swss did not bring the ports of ${port} back"
  }
  heal_mark="$(failure_count)"
}
# ports_up succeeds when every configured port of the parent is in APPL_DB,
# STATE_DB and the kernel after port initialisation.
ports_up() {
  local c
  [[ "$(db APPL_DB EXISTS PORT_TABLE:PortInitDone)" == 1 ]] || return 1
  for c in "${children[@]}"; do
    [[ "$(cdb EXISTS "'PORT|${c}'")" == 1 ]] || continue
    [[ "$(db APPL_DB EXISTS "'PORT_TABLE:${c}'")" == 1 && "$(db STATE_DB EXISTS "'PORT_TABLE|${c}'")" == 1 ]] || return 1
    vlab::ssh "${ip}" "ip link show ${c}" >/dev/null 2>&1 || return 1
  done
}

# snapshot FILE PATTERN... keeps the CONFIG_DB entries matching the patterns
# on the switch; restore FILE PATTERN... deletes what matches them now and
# writes the kept entries back.
snapshot() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "$@")" <<'EOF'
import json, os, sys
from swsscommon.swsscommon import SonicV2Connector
d = SonicV2Connector(use_unix_socket_path=False)
d.connect(d.CONFIG_DB)
out = {}
for pattern in sys.argv[2:]:
    for key in d.keys(d.CONFIG_DB, pattern) or []:
        out[key] = d.get_all(d.CONFIG_DB, key)
with open(os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w") as f:
    json.dump(out, f)
EOF
}
restore() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "$@")" <<'EOF'
import json, sys
from swsscommon.swsscommon import ConfigDBConnector, SonicV2Connector
d = SonicV2Connector(use_unix_socket_path=False)
d.connect(d.CONFIG_DB)
c = ConfigDBConnector()
c.connect()
kept = json.load(open(sys.argv[1]))
# Entries that remain are updated in place (set_entry removes extra fields),
# so a kept PORT entry is never deleted and added again.
for pattern in sys.argv[2:]:
    for key in d.keys(d.CONFIG_DB, pattern) or []:
        if key not in kept:
            table, rest = key.split("|", 1)
            c.set_entry(table, rest, None)
for key, fields in kept.items():
    if d.get_all(d.CONFIG_DB, key) != fields:
        table, rest = key.split("|", 1)
        c.set_entry(table, rest, fields)
EOF
}

# The last routed port without a lab link (no LLDP neighbour) that has a
# host interface. SONiC-VS binds the host interface of EthernetN to the VM
# NIC eth(N/4+1); a port whose NIC is missing has none (orchagent logs
# "Failed to create host interface") and orchagent aborts when the port is
# removed, by the agent or by the CLI ("Remove hostif for the port failed").
port="$(vlab::ssh "${ip}" "bash -s" <<'EOF' | tr -d '\r'
bad=$(sudo grep -ohE 'Failed to create host interface for port Ethernet[0-9]+$' /var/log/syslog | awk '{print $NF}' | sort -u)
usable=()
for p in $(sonic-db-cli CONFIG_DB KEYS 'PORT|Ethernet*' | sed 's/^PORT|//' | sort -rV); do
  n=${p#Ethernet}
  grep -qx "$p" <<<"$bad" && continue
  ip link show "eth$((n / 4 + 1))" >/dev/null 2>&1 && ip link show "$p" >/dev/null 2>&1 || continue
  [ -n "$(sonic-db-cli CONFIG_DB KEYS "INTERFACE|$p|*")" ] || continue
  [ "$(sonic-db-cli APPL_DB EXISTS "LLDP_ENTRY_TABLE:$p")" = 0 ] || continue
  usable+=("$p")
done
# A port without a link first, so the lab's links stay up.
for p in "${usable[@]}"; do
  [ "$(sonic-db-cli APPL_DB HGET "PORT_TABLE:$p" oper_status)" = up ] && continue
  echo "$p"
  exit 0
done
[ "${#usable[@]}" = 0 ] || echo "${usable[0]}"
EOF
)"
[[ -n "${port}" ]] || vlab::skip "${sw}: no routed front-panel port with a host interface"
n="${port#Ethernet}"
lanes="$(cdb HGET "'PORT|${port}'" lanes)"
alias="$(cdb HGET "'PORT|${port}'" alias)"
index="$(cdb HGET "'PORT|${port}'" index)"
speed="$(cdb HGET "'PORT|${port}'" speed)"
IFS=, read -r -a lane <<<"${lanes}"
((${#lane[@]} == 4)) && [[ "${speed}" =~ ^[0-9]+000$ && -n "${index}" ]] || vlab::skip "${sw}: ${port} has lanes '${lanes}', speed '${speed}', index '${index}': need 4 lanes"
children=("${port}" "Ethernet$((n + 1))" "Ethernet$((n + 2))" "Ethernet$((n + 3))")
for c in "${children[@]:1}"; do
  [[ -z "$(cdb EXISTS "'PORT|${c}'" | grep -x 1)" ]] || vlab::skip "${sw}: ${c} exists; ${port} cannot be split"
done
platform="$(cdb HGET "'DEVICE_METADATA|localhost'" platform)"
hwsku="$(cdb HGET "'DEVICE_METADATA|localhost'" hwsku)"
dev="/usr/share/sonic/device/${platform}"
vlab::ssh "${ip}" "test ! -e ${dev}/platform.json && test ! -e ${dev}/${hwsku}/hwsku.json" ||
  vlab::skip "${sw}: ${platform} has its own platform files; this scenario installs lab ones"
[[ -z "$(cdb KEYS "'BREAKOUT_CFG|*'")" ]] || vlab::skip "${sw}: CONFIG_DB already has BREAKOUT_CFG"
[[ -z "$(cdb KEYS "'PORT_QOS_MAP|*'")$(cdb KEYS "'TC_TO_QUEUE_MAP|*'")" ]] || vlab::skip "${sw}: CONFIG_DB already has QoS maps"
[[ -n "$(cdb KEYS "'INTERFACE|${port}|*'")" ]] || vlab::skip "${sw}: ${port} is not routed"

g=$((speed / 1000))
one="1x${g}G[10G]"
four="4x$((g / 4))G"
if [[ "${alias}" =~ ^(.*[^0-9])${n}$ ]]; then
  prefix="${BASH_REMATCH[1]}"
  aliases=("${prefix}${n}" "${prefix}$((n + 1))" "${prefix}$((n + 2))" "${prefix}$((n + 3))")
else
  aliases=("${alias}" "${alias}-1" "${alias}-2" "${alias}-3")
fi

name="vlab-breakout-$(tr '[:upper:]' '[:lower:]' <<<"${port}")-${sw}"
snap=/root/vlab-047-config.json
patterns=("PORT|${children[0]}" "PORT|${children[1]}" "PORT|${children[2]}" "PORT|${children[3]}" "BREAKOUT_CFG|*" "INTERFACE|${port}" "INTERFACE|${port}|*" "PORT_QOS_MAP|*" "TC_TO_QUEUE_MAP|*")
installed=""
restarted=""
swss_paused=""
cleanup() {
  set +e
  [[ -z "${swss_paused}" ]] || vlab::ssh "${ip}" "docker unpause swss" >/dev/null 2>&1
  [[ -z "${removed_oid:-}" ]] || db COUNTERS_DB HSET COUNTERS_PORT_NAME_MAP "'${port}'" "'${removed_oid}'" >/dev/null 2>&1
  [[ -z "${short_ref:-}" ]] || cdb DEL "'${short_ref}'" >/dev/null 2>&1
  kubectl delete switchportbreakout "${name}" --ignore-not-found --wait=false >/dev/null 2>&1
  if [[ -n "${installed}" ]]; then
    # Children first, so orchagent removes them before the parent returns.
    for c in "${children[@]:1}"; do cdb DEL "'PORT|${c}'" >/dev/null; done
    sleep 5
    restore "${snap}" "${patterns[@]}"
    [[ -z "${heal_mark:-}" ]] || { sleep 10; heal_vs; }
    vlab::ssh "${ip}" "sudo rm -f ${dev}/platform.json ${dev}/${hwsku}/hwsku.json ${snap}"
  fi
  if [[ -n "${restarted}" ]]; then
    recovery_journal
    restart_agent "${agent_args[@]}"
  fi
  [[ -z "${installed}" ]] || vlab::ssh "${ip}" "sudo config save -y" >/dev/null 2>&1
}
trap cleanup EXIT

vlab::sync_saved_config "${ip}"
snapshot "${snap}" "${patterns[@]}"
installed=yes

# The platform files, in the format of sonic-buildimage's
# platform/vs/docker-sonic-vs/{platform,hwsku}.json, for this port.
vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "${dev}" "${hwsku}" "${port}" "${lanes}" "${index}" "${one}" "${four}" "${aliases[@]}")" <<'EOF'
import json, os, sys
dev, hwsku, port, lanes, index, one, four = sys.argv[1:8]
aliases = sys.argv[8:]
os.makedirs(os.path.join(dev, hwsku), exist_ok=True)
platform = {"interfaces": {port: {"index": ",".join([index] * 4), "lanes": lanes, "breakout_modes": {
    one: aliases[:1], four: aliases}}}}
with open(os.path.join(dev, "platform.json"), "w") as f:
    json.dump(platform, f, indent=4)
with open(os.path.join(dev, hwsku, "hwsku.json"), "w") as f:
    json.dump({"interfaces": {port: {"default_brkout_mode": one}}}, f, indent=4)
EOF
# The current mode, as SONiC records it on a platform with platform.json,
# and a default QoS row on every port as qos_config.j2 renders it.
cdb HSET "'BREAKOUT_CFG|${port}'" brkout_mode "'${one}'" >/dev/null
cdb HSET "'PORT|${port}'" subport 0 >/dev/null
cdb HSET "'TC_TO_QUEUE_MAP|VLAB047'" 0 0 >/dev/null
for p in $(cdb KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//'); do
  cdb HSET "'PORT_QOS_MAP|${p}'" tc_to_queue_map VLAB047 >/dev/null
done
vlab::log "${sw}: ${port} (lanes ${lanes}) offers ${one} and ${four}; default PORT_QOS_MAP on every port"

heal_mark="$(failure_count)"
restarted=yes
recovery_journal "${journal}"
restart_agent "${breakout_args[@]}"
vlab::log "${sw}: agent restarted with ${breakout_args[*]}"
before="$(rows "${children[@]}")"

# 1. Observation.
kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchPortBreakout
metadata:
  name: ${name}
spec:
  switchRef:
    name: ${sw}
  port: ${port}
  mode: ${one}
  managementPolicy: Observe
EOF
observed() { [[ "$(field '{.status.mode}')" == "${one}" ]] && field '{.status.supportedModes}' | grep -qF "${four}"; }
vlab::wait_for 180 5 "${name} to observe ${one}" observed || {
  dump
  vlab::die "${name}: not observed: $(message)"
}
vlab::log "${name}: observed ${one}, supported $(field '{.status.supportedModes}')"

# 2. The routed port refuses; BGP neighbours, loopback and default QoS do not.
# A neutral table stands for VLAN_SUB_INTERFACE|Eth<n>.10, so that no
# sub-interface is created on the switch.
short_ref="VLAB047_REF|Eth${port#Ethernet}.10"
cdb HSET "'${short_ref}'" note vlab >/dev/null
kubectl patch switchportbreakout "${name}" --type merge -p "{\"spec\":{\"mode\":\"${four}\",\"managementPolicy\":\"Manage\"}}" >/dev/null
vlab::wait_for 240 5 "${name} to be refused for INTERFACE|${port}" says "INTERFACE|${port}" || {
  dump
  vlab::die "${name}: no refusal naming INTERFACE|${port}: $(message)"
}
msg="$(message)"
vlab::log "${name}: ${msg}"
for unwanted in BGP_NEIGHBOR LOOPBACK_INTERFACE PORT_QOS_MAP; do
  grep -qF "${unwanted}" <<<"${msg}" && vlab::die "${name}: ${unwanted} blocks the breakout (#157): ${msg}"
done
grep -qF "${short_ref}" <<<"${msg}" || vlab::die "${name}: ${short_ref} (short sub-interface name) does not block the breakout (#190): ${msg}"
[[ "$(rows "${children[@]}")" == "${before}" ]] || vlab::die "the refused breakout changed PORT entries"
cdb DEL "'${short_ref}'" >/dev/null
short_ref=""

# 3. Killed between deletion and addition: rolled back. The request is
# observed only while the IP goes: the agent does not start while orchagent
# still holds a router interface or neighbours on the port, and it would
# wait for them while swss is paused.
kubectl patch switchportbreakout "${name}" --type merge -p '{"spec":{"managementPolicy":"Observe"}}' >/dev/null
for key in $(cdb KEYS "'INTERFACE|${port}*'"); do cdb DEL "'${key}'" >/dev/null; done
released() {
  [[ -z "$(db APPL_DB KEYS "'INTF_TABLE:${port}*'")$(db APPL_DB KEYS "'NEIGH_TABLE:${port}:*'")" ]] || return 1
  vlab::ssh "${ip}" "bash -s -- ${port}" <<'EOF2'
oid=$(sonic-db-cli COUNTERS_DB HGET COUNTERS_PORT_NAME_MAP "$1")
for k in $(sonic-db-cli ASIC_DB KEYS 'ASIC_STATE:SAI_OBJECT_TYPE_ROUTER_INTERFACE:*'); do
  [ "$(sonic-db-cli ASIC_DB HGET "$k" SAI_ROUTER_INTERFACE_ATTR_PORT_ID)" != "${oid}" ] || exit 1
done
EOF2
}
vlab::wait_for 300 5 "orchagent to release ${port}" released || {
  dump
  vlab::die "orchagent still holds ${port} after its IP was removed"
}
vlab::log "${sw}: orchagent released ${port} after its IP was removed"
swss_paused=yes
vlab::ssh "${ip}" "docker pause swss" >/dev/null
kubectl patch switchportbreakout "${name}" --type merge -p '{"spec":{"managementPolicy":"Manage"}}' >/dev/null
deleted() { [[ "$(cdb EXISTS "'PORT|${port}'")" == 0 ]]; }
vlab::wait_for 300 1 "the agent to delete PORT|${port}" deleted || {
  dump
  vlab::die "${name}: the agent did not delete PORT|${port}: $(message)"
}
phase="$(vlab::ssh "${ip}" "docker kill ${VLAB_AGENT_CONTAINER} >/dev/null && sudo python3 -c 'import json; print(json.load(open(\"${journal}/breakout.json\"))[\"phase\"])'" | tr -d '\r')"
vlab::log "${sw}: agent killed after deleting PORT|${port}; journal phase ${phase}"
[[ "${phase}" == applying || "${phase}" == rolling-back ]] || vlab::die "journal phase ${phase}, want applying"
[[ -z "$(cdb EXISTS "'PORT|${children[1]}'" | grep -x 1)" ]] || vlab::die "new ports were added before the old ones were removed"
vlab::ssh "${ip}" "docker unpause swss" >/dev/null
swss_paused=""
sleep 10
vlab::ssh "${ip}" "docker start ${VLAB_AGENT_CONTAINER}" >/dev/null
vlab::wait_for 60 2 "the agent on ${sw}" vlab::agent_tls_ok "${ip}" || vlab::die "the agent on ${sw} did not come back"
vlab::wait_for 300 5 "${name} to report the rollback" says "rolled back" || {
  dump
  vlab::die "${name}: no rollback reported: $(message)"
}
vlab::log "${name}: $(message)"
vlab::ssh "${ip}" "docker logs ${VLAB_AGENT_CONTAINER} 2>&1 | grep 'breakout recovery'" | tr -d '\r' || vlab::die "the agent did not log a breakout recovery at start"
[[ "$(rows "${children[@]}")" == "${before}" ]] || {
  diff <(echo "${before}") <(rows "${children[@]}") >&2 || true
  vlab::die "the rollback did not restore the PORT entries"
}
[[ "$(cdb HGET "'BREAKOUT_CFG|${port}'" brkout_mode)" == "${one}" && "$(cdb HGET "'PORT_QOS_MAP|${port}'" tc_to_queue_map)" == VLAB047 ]] ||
  vlab::die "the rollback did not restore BREAKOUT_CFG|${port} or PORT_QOS_MAP|${port}"
# SwitchConfig transactions save the whole running configuration meanwhile,
# so only the port layout of the saved file is checked.
saved_layout "${one}" "${port}" || vlab::die "the saved configuration does not hold the previous layout of ${port}"
appl_back() { [[ "$(db APPL_DB EXISTS "'PORT_TABLE:${port}'")" == 1 && "$(db STATE_DB EXISTS "'PORT_TABLE|${port}'")" == 1 ]]; }
vlab::wait_for 60 2 "${port} back in APPL_DB and STATE_DB" appl_back || vlab::die "${port} is not back in APPL_DB/STATE_DB"
sleep 30
says "not attempted again" && [[ "$(rows "${children[@]}")" == "${before}" ]] ||
  vlab::die "${name}: the rolled-back request was attempted again: $(message)"

hostifs_created "the rollback at agent start"

# 3b. Without the port's OID in COUNTERS_DB the agent cannot check that
# orchagent removed the port from ASIC_DB: the changed request waits and
# changes nothing. The OID is put back as it was.
removed_oid="$(db COUNTERS_DB HGET COUNTERS_PORT_NAME_MAP "'${port}'")"
[[ "${removed_oid}" == oid:0x* ]] || vlab::die "COUNTERS_DB has no OID for ${port}: ${removed_oid}"
db COUNTERS_DB HDEL COUNTERS_PORT_NAME_MAP "'${port}'" >/dev/null
kubectl patch switchportbreakout "${name}" --type merge -p '{"spec":{"childAdminState":"Up"}}' >/dev/null
vlab::wait_for 180 5 "${name} to wait for the OID of ${port}" says "has no OID for ${port}" || {
  dump
  vlab::die "${name}: no refusal naming the missing OID of ${port}: $(message)"
}
vlab::log "${name}: $(message)"
[[ "$(rows "${children[@]}")" == "${before}" ]] || vlab::die "the breakout without an OID changed PORT entries"
# Observe while the OID goes back: the controller retries failed requests
# with a growing backoff, and a successful observation resets it, so the
# split below starts at once (as in step 3).
kubectl patch switchportbreakout "${name}" --type merge -p '{"spec":{"managementPolicy":"Observe"}}' >/dev/null
db COUNTERS_DB HSET COUNTERS_PORT_NAME_MAP "'${port}'" "'${removed_oid}'" >/dev/null
removed_oid=""
sleep 10
kubectl patch switchportbreakout "${name}" --type merge -p '{"spec":{"managementPolicy":"Manage"}}' >/dev/null

# 4. Split (the request of 3b, now with the OID back).
# Only a status of the Manage generation counts: the observation before it
# still reports the rolled-back request of step 3.
split_done() {
  ports
  [[ "$(field '{.status.observedGeneration}')" == "$(field '{.metadata.generation}')" ]] && ! says "Observation only" || return 1
  ready "${four}" || says "was rolled back: "
}
vlab::wait_for 300 5 "${name} to split ${port} to ${four}" split_done || {
  dump
  vlab::die "${name}: split not confirmed: $(message)"
}
if ! ready "${four}"; then
  # The transition failed and the agent restored the previous layout.
  dump
  [[ "$(native "$(rows "${children[@]}")")" == "$(native "${before}")" ]] || vlab::die "the in-request rollback did not restore ${port}"
  vlab::die "${name}: split rolled back: $(message)"
fi
agent_full="$(rows "${children[@]}")"
agent_rows="$(native "${agent_full}")"
vlab::log "${name}: split; the agent wrote:"$'\n'"${agent_rows}"
for c in "${children[@]}"; do
  [[ "$(cdb HGET "'PORT_QOS_MAP|${c}'" tc_to_queue_map)" == VLAB047 ]] || vlab::die "no default PORT_QOS_MAP for ${c}"
done
saved_layout "${four}" "${children[@]}" || vlab::die "the saved configuration does not hold the split"
# 5. The entries config interface breakout writes for the same mode, for
# every field it writes.
want_rows="$(cli_rows "${four}")"
[[ -n "${want_rows}" ]] || vlab::die "portconfig.get_child_ports returned nothing for ${four}"
got_rows="$(grep -E " ($(awk '{print $2}' <<<"${want_rows}" | sort -u | paste -sd'|')) " <<<"${agent_full}" || true)"
got_rows="$(sort <<<"${got_rows}")"
want_rows="$(sort <<<"${want_rows}")"
[[ "${got_rows}" == "${want_rows}" ]] || {
  diff <(echo "${want_rows}") <(echo "${got_rows}") >&2 || true
  vlab::die "the agent's PORT entries differ from those config interface breakout writes"
}
vlab::log "${sw}: the agent's PORT entries for ${four} equal those config interface breakout writes (portconfig.get_child_ports)"
hostifs_created "the split"

# 6. Merge.
kubectl patch switchportbreakout "${name}" --type merge -p "{\"spec\":{\"mode\":\"${one}\"}}" >/dev/null
vlab::wait_for 300 5 "${name} to merge ${port} to ${one}" ready "${one}" || {
  dump
  vlab::die "${name}: merge not confirmed: $(message)"
}
[[ "$(native "$(rows "${children[@]}")")" == "$(native "${before}")" ]] || vlab::die "the merge did not restore ${port}"
vlab::log "${name}: merged back"

hostifs_created "the merge"

# 7. The same split with the config CLI itself. The claim goes first, so the
# controller does not merge the port back meanwhile. The CLI refuses ports
# with dependencies, so the port's default QoS row goes too.
kubectl delete switchportbreakout "${name}" --wait=true >/dev/null
cdb DEL "'PORT_QOS_MAP|${port}'" >/dev/null
out="$(vlab::ssh "${ip}" "sudo config interface breakout ${port} '${four}' -y" 2>&1)" || {
  printf '%s\n' "${out}" | tail -20 >&2
  vlab::die "config interface breakout ${port} ${four} failed"
}
ran_rows="$(native "$(rows "${children[@]}")")"
vlab::ssh "${ip}" "sudo config interface breakout ${port} '${one}' -y" >/dev/null 2>&1 || vlab::log "config interface breakout ${port} ${one} failed; the cleanup restores ${port}"
# The CLI's own transition is not the agent's: when SONiC-VS creates no host
# interface for it (the VS hostif limitation), only log it. heal_mark stays,
# so heal_vs restarts swss in the cleanup (kubermatic-labs/sonic-operator#195).
cli_hits="$(hostif_failures | tail -n +"$((heal_mark + 1))")"
[[ -z "${cli_hits}" ]] || vlab::log "${sw}: config interface breakout left a port of ${port} without a host interface (SONiC-VS, not the agent); the cleanup heals it:"$'\n'"${cli_hits}"
[[ "${agent_rows}" == "${ran_rows}" ]] || {
  diff <(echo "${agent_rows}") <(echo "${ran_rows}") >&2 || true
  vlab::die "the agent's PORT entries differ from those config interface breakout wrote"
}
vlab::log "${sw}: config interface breakout ${port} ${four} wrote the same PORT entries as the agent"
