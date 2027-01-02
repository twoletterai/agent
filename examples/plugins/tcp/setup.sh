#!/bin/sh
# Installs the one Python library this plugin needs, in its own folder.
set -eu
python3 -m venv .venv
.venv/bin/pip install --quiet 'websockets>=14,<17'
echo "Done."
