#!/usr/bin/env bash
# Dedicated controller only. Playwright executes copied text in these clean
# client environments after setup; application dependencies do not change.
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
for client in python adk langchain; do
  python3 -m venv "$work/$client"
  wheel="${wheels[0]}"
  if [[ "$client" != python ]]; then wheel+="[$client]"; fi
  "$work/$client/bin/python" -m pip --disable-pip-version-check install 'pip==26.2.1'
  "$work/$client/bin/python" -m pip --disable-pip-version-check install "$wheel"
  "$work/$client/bin/python" -m pip check
done
mkdir -m 700 "$work/node"
npm --prefix "$work/node" install --ignore-scripts --no-audit --no-fund @modelcontextprotocol/sdk@1.32.2
printf '%s\n' 'onboarding clean client installations: one wheel; Python, ADK, LangChain, Node SDK'
