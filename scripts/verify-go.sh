#!/usr/bin/env sh
# The build and the tests are the same as in .github/workflows/go.yml. CI doesn't check the markdown.
set -eu
cd "$(dirname "$0")/.."
# Markdown is wrapped at 78 characters. If this says "would reformat", run the same command without --check to fix it.
go run github.com/jbeda/mdreflow/cmd/mdreflow@v0.3.0 --mode wrap --max-width 78 --check .
go build -v ./...
go test -short -v ./...
