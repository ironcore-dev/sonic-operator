#!/usr/bin/env bash

set -e
shopt -s globstar

BASEDIR=$( cd -- "$( dirname -- "${BASH_SOURCE[0]}" )" &> /dev/null && pwd )
export TERM="xterm-256color"

bold="$(tput bold)"
red="$(tput setaf 1)"
green="$(tput setaf 2)"
normal="$(tput sgr0)"

# build PATH DIR builds the kustomization in PATH, named DIR in the output.
build() {
  local path="$1" dir="$2"
  echo "${bold}Validating $dir${normal}"
  if ! kustomize_output="$(kustomize build "$path" 2>&1)"; then
    echo "${red}Kustomize build $dir failed:"
    echo "$kustomize_output"
    exit 1
  fi
  echo "${green}Successfully validated $dir${normal}"
}

components=()
for kustomization in "$BASEDIR"/../config/**/kustomization.yaml; do
  path="$(dirname "$kustomization")"
  dir="$(realpath --relative-to "$BASEDIR"/.. "$path")"
  # A component cannot be built on its own; it is built below with every
  # install profile.
  if grep -q '^kind: Component' "$kustomization"; then
    components+=("$path")
    continue
  fi
  build "$path" "$dir"
done

# Every component of config/install/components on every install profile.
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
for profile in "$BASEDIR"/../config/install/*/; do
  profile="$(realpath "$profile")"
  [[ "$(basename "$profile")" != components ]] || continue
  for component in "${components[@]}"; do
    component="$(realpath "$component")"
    cat >"$tmp/kustomization.yaml" <<EOF
resources:
- $(realpath --relative-to "$tmp" "$profile")
components:
- $(realpath --relative-to "$tmp" "$component")
EOF
    build "$tmp" "$(realpath --relative-to "$BASEDIR"/.. "$profile") with $(realpath --relative-to "$BASEDIR"/.. "$component")"
  done
done
