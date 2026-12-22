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

# What CI runs, minus `nix flake check`.
check: fmt-check lint test

flake-check:
    nix flake check --quiet
