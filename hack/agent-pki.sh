#!/usr/bin/env bash
# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0
#
# Issues the certificates of the manager-to-agent mTLS connection (push
# delivery) with openssl, without cert-manager:
#
#   hack/agent-pki.sh ca      DIR                    the CA: DIR/ca.crt, DIR/ca.key
#   hack/agent-pki.sh manager DIR                    the manager's client certificate:
#                                                    DIR/manager/tls.crt, tls.key
#   hack/agent-pki.sh switch  DIR SWITCH HOST...     a switch agent's server certificate:
#                                                    DIR/switches/SWITCH/tls.crt, tls.key, ca.crt
#
# HOST is the switch's spec.management.host, exactly as written there (an IP
# address or a DNS name); the manager checks the agent's certificate against
# it. Give more than one HOST only for names that all belong to this switch.
#
# DIR must be outside any git work tree and is created with mode 0700; every
# private key is written with mode 0600 and never printed. Existing files are
# never overwritten: to renew, move the old directory aside first (keep it
# until the new certificate works). Lifetimes in days: CA_DAYS (default
# 1825) and DAYS (default 365). See docs/installation/kustomize.md.

set -euo pipefail
umask 077

CA_DAYS="${CA_DAYS:-1825}"
DAYS="${DAYS:-365}"

die() {
  echo "agent-pki: $*" >&2
  exit 1
}

usage() {
  sed -n '5,22p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2
  exit 2
}

command -v openssl >/dev/null 2>&1 || die "openssl is required"

# private_dir DIR creates DIR with mode 0700, or checks that an existing DIR
# is a directory that only its owner can read, and refuses a DIR inside a git
# work tree, where a key could be committed.
private_dir() {
  local dir="$1" existing="$1"
  # Check before anything is created: the nearest existing ancestor.
  while [[ ! -e "${existing}" ]]; do
    existing="$(dirname -- "${existing}")"
  done
  if git -C "${existing}" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    die "${dir} is inside a git work tree; keep private keys outside of repositories"
  fi
  if [[ -e "${dir}" ]]; then
    [[ -d "${dir}" && ! -L "${dir}" ]] || die "${dir} is not a directory"
    [[ -O "${dir}" ]] || die "${dir} is not owned by you"
    local mode
    mode="$(stat -c '%a' "${dir}")"
    [[ "${mode}" == 700 ]] || die "${dir} has mode ${mode}; it must be 0700 (chmod 700 ${dir})"
  else
    # umask 077: parents created here are 0700 too.
    mkdir -p "${dir}"
    chmod 0700 "${dir}"
  fi
}

# absent FILE... refuses to overwrite.
absent() {
  local f
  for f in "$@"; do
    [[ ! -e "${f}" ]] || die "${f} exists; move it aside to issue a new one, nothing was written"
  done
}

new_key() {
  openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1" 2>/dev/null ||
    die "could not create the private key $1"
  chmod 0600 "$1"
}

serial() {
  echo "0x$(openssl rand -hex 16)"
}

# sign KEY CN EXTFILE OUT signs a certificate for KEY with the CA in ${dir}.
sign() {
  local key="$1" cn="$2" ext="$3" out="$4" csr
  csr="$(mktemp "${dir}/.csr.XXXXXX")"
  if ! openssl req -new -key "${key}" -subj "/CN=${cn}" -out "${csr}" 2>/dev/null; then
    rm -f "${csr}"
    die "could not create the request for ${cn}"
  fi
  if ! openssl x509 -req -in "${csr}" -CA "${dir}/ca.crt" -CAkey "${dir}/ca.key" \
    -set_serial "$(serial)" -days "${DAYS}" -extfile "${ext}" -out "${out}" 2>/dev/null; then
    rm -f "${csr}" "${out}"
    die "could not sign the certificate for ${cn}"
  fi
  rm -f "${csr}"
  chmod 0644 "${out}"
}

show() {
  openssl x509 -in "$1" -noout -subject -enddate -ext subjectAltName,extendedKeyUsage 2>/dev/null ||
    openssl x509 -in "$1" -noout -subject -enddate
}

require_ca() {
  [[ -s "${dir}/ca.crt" && -s "${dir}/ca.key" ]] ||
    die "${dir} holds no CA; run: $0 ca ${dir}"
}

cmd="${1:-}"
[[ -n "${cmd}" && $# -ge 2 ]] || usage
dir="$2"
shift 2

case "${cmd}" in
ca)
  [[ $# -eq 0 ]] || usage
  private_dir "${dir}"
  absent "${dir}/ca.key" "${dir}/ca.crt"
  new_key "${dir}/ca.key"
  openssl req -x509 -new -key "${dir}/ca.key" -subj "/CN=sonic-operator agent CA" \
    -set_serial "$(serial)" -days "${CA_DAYS}" \
    -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -out "${dir}/ca.crt" 2>/dev/null || die "could not create the CA certificate"
  chmod 0644 "${dir}/ca.crt"
  show "${dir}/ca.crt"
  echo "CA written to ${dir}/ca.crt; its key ${dir}/ca.key signs every certificate below. Keep it offline."
  ;;
manager)
  [[ $# -eq 0 ]] || usage
  private_dir "${dir}"
  require_ca
  out="${dir}/manager"
  private_dir "${out}"
  absent "${out}/tls.key" "${out}/tls.crt"
  ext="$(mktemp "${dir}/.ext.XXXXXX")"
  trap 'rm -f "${ext}"' EXIT
  printf '%s\n' "basicConstraints=critical,CA:FALSE" "keyUsage=critical,digitalSignature" \
    "extendedKeyUsage=clientAuth" >"${ext}"
  new_key "${out}/tls.key"
  sign "${out}/tls.key" sonic-operator-controller-manager "${ext}" "${out}/tls.crt"
  show "${out}/tls.crt"
  echo "manager client certificate written to ${out}/tls.crt and tls.key"
  ;;
switch)
  [[ $# -ge 2 ]] || usage
  name="$1"
  shift
  [[ "${name}" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]] || die "${name} is not a Switch name"
  sans=()
  for host in "$@"; do
    if [[ "${host}" =~ ^[0-9.]+$ || "${host}" == *:* ]]; then
      sans+=("IP:${host}")
    elif [[ "${host}" =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ ]]; then
      sans+=("DNS:${host}")
    else
      die "${host} is neither an IP address nor a DNS name"
    fi
  done
  private_dir "${dir}"
  require_ca
  private_dir "${dir}/switches"
  out="${dir}/switches/${name}"
  private_dir "${out}"
  absent "${out}/tls.key" "${out}/tls.crt" "${out}/ca.crt"
  ext="$(mktemp "${dir}/.ext.XXXXXX")"
  trap 'rm -f "${ext}"' EXIT
  printf '%s\n' "basicConstraints=critical,CA:FALSE" "keyUsage=critical,digitalSignature" \
    "extendedKeyUsage=serverAuth" "subjectAltName=$(IFS=,; echo "${sans[*]}")" >"${ext}"
  new_key "${out}/tls.key"
  sign "${out}/tls.key" "${name}" "${ext}" "${out}/tls.crt"
  cp "${dir}/ca.crt" "${out}/ca.crt"
  chmod 0644 "${out}/ca.crt"
  show "${out}/tls.crt"
  echo "agent certificate of ${name} written to ${out}/ (tls.crt, tls.key, ca.crt)"
  ;;
*)
  usage
  ;;
esac
