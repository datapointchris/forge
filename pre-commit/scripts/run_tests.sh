#!/bin/bash
# Run the pyproject merge script's tests, in the environment its lock fixes.
set -e

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
cd "$SCRIPT_DIR"

uv sync --quiet --locked --script merge_pyproject_tools.py
python="$(uv python find --script merge_pyproject_tools.py)"
"$python" -B test_merge_pyproject_tools.py
