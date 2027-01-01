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

# The suite where /usr/bin holds only env and /bin only sh, as on NixOS (nix/bare-host.nix).
# -count=1: Go's test cache does not see that the directories differ, and would replay `just test`'s results.
# No -race, which needs a C compiler and the dev shell has none; `just test` has it.
# The modules are fetched before, as the root has no resolver. GOFLAGS reaches the `go build` a test runs too.
[linux]
test-bare:
    go mod download
    CGO_ENABLED=0 GOPROXY=off GOFLAGS='-trimpath -buildvcs=false' bare-host gotestsum -- -count=1 ./...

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

# What CI runs, minus `nix flake check` and, as it is for Linux only, `test-bare`.
check: fmt-check lint agents-check test

flake-check:
    nix flake check --quiet
