#!/usr/bin/env bash
# Only these clients need the onboarding stack and its built-in OAuth grants.
set -euo pipefail
[[ -f /.dockerenv && "$DENSE_MEM_E2E_RUNTIME" == production && "$DENSE_MEM_E2E_SCENARIO" == onboarding ]]
: "${DENSE_MEM_E2E_ONBOARDING_PRIVATE:?private controller workspace required}"
work="$DENSE_MEM_E2E_ONBOARDING_PRIVATE"
[[ -d "$work" && ! -L "$work" ]]
umask 077

apt-get update -qq -o APT::Update::Error-Mode=any
apt-get install -y -qq --no-install-recommends python3 python3-venv
python3 -m venv "$work/build"
"$work/build/bin/python" -m pip --disable-pip-version-check install 'pip==26.2.1'
"$work/build/bin/python" -m pip --disable-pip-version-check wheel --no-deps --wheel-dir "$work/wheel" /workspace/packages/python
wheels=("$work/wheel"/densemem-*.whl)
[[ "${#wheels[@]}" == 1 && -f "${wheels[0]}" ]]
python3 -m venv "$work/adk"
"$work/adk/bin/python" -m pip --disable-pip-version-check install 'pip==26.2.1'
"$work/adk/bin/python" -m pip --disable-pip-version-check install "${wheels[0]}[adk]"
"$work/adk/bin/python" -m pip check
mkdir -m 700 "$work/node"
npm --prefix "$work/node" install --ignore-scripts --no-audit --no-fund @modelcontextprotocol/sdk@1.32.2
cp /workspace/tests/uat/onboarding-sdk.mjs "$work/node/"
printf '%s\n' 'onboarding clean client installations: ADK wheel and Node SDK'
