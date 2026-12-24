# quartermaster — run `just` for the recipe list.

default:
    @just --list

build:
    go build -o bin/worklog ./worklog/cmd/worklog

# -trimpath and -buildvcs=false keep test results cached across jj workspaces.
# bosun/internal/worklog's TestRealWorklog builds the worklog with `go build`, a subprocess the test
# cache does not track, so it runs with -count=1: a worklog change re-runs it. Everything else stays cached.
test:
    #!/usr/bin/env bash
    set -u
    # The two runs overlap, and both always finish: a failure in one must not hide the other.
    gotestsum -- -race -trimpath -buildvcs=false -skip TestRealWorklog ./... &
    rest=$!
    status=0
    gotestsum -- -race -count=1 -trimpath -buildvcs=false -run TestRealWorklog ./bosun/internal/worklog || status=1
    wait "$rest" || status=1
    exit $status

fmt:
    gofmt -s -w .
    treefmt

# `treefmt` is the flake's formatter, on the dev shell's PATH: `nix fmt` without nix.
fmt-check:
    test -z "$(gofmt -s -l .)"
    treefmt --ci

lint:
    golangci-lint run ./...

# CLAUDE.md stays a symlink to AGENTS.md, so agent instructions have one source.
agents-check:
    #!/usr/bin/env bash
    set -euo pipefail
    if [ ! -L CLAUDE.md ] || [ "$(readlink CLAUDE.md)" != "AGENTS.md" ] || [ ! -f AGENTS.md ]; then
        echo "CLAUDE.md must be a symlink to AGENTS.md" >&2
        exit 1
    fi

# What CI runs, minus `nix flake check`.
check: fmt-check lint agents-check test

flake-check:
    nix flake check --quiet
