#!/bin/sh
# Prepare this host for the S3 tool package. Edit to match the server you chose.
set -eu
if ! command -v uvx >/dev/null 2>&1; then
  echo "Installing uv (provides uvx)..."
  curl -LsSf https://astral.sh/uv/install.sh | sh
fi
echo "Done. Make sure AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY are set for the agent."
