# PlanB

A daemonless, recursive container runtime built in Go combining **Plan 9's `9P2000` namespace philosophy** with **native Linux execution** (`Namespaces` + `cgroups v2` + `pivot_root`).

## Architecture

- **Control Plane (Pure Plan 9):** Every running entity is a recursive `Box` exposing a live `9P2000` control tree (`/ctl`, `/status`, `/limits/*`, `/children/*`, `/srv/*`).
- **Execution Plane (Native Linux):** Executes unmodified Linux ELF binaries inside kernel namespaces with hierarchical `cgroups v2` budgets.
- **Cross-Platform Core:** Budget math, recursive Box tree supervision, and the `9P2000` wire server/client are 100% pure Go and verified natively on both macOS and Linux.

## Build & Test

```bash
# Run full unit & integration test suite
go test -v ./...

# Build for local host
go build -o bin/planb ./cmd/planb

# Cross-compile static binary for Linux ARM64 (e.g., Lima/VM on Apple Silicon)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/planb-linux-arm64 ./cmd/planb
```

## Quick Demo (In-Memory / Local 9P Mode)

```bash
# Start a root box serving its live 9P2000 control tree on a Unix socket
./bin/planb serve --name root --mem 2G --cpu 100% --sock /tmp/planb.sock

# In another terminal, inspect and spawn recursive child boxes over 9P2000
./bin/planb ls / --sock /tmp/planb.sock
./bin/planb write /ctl "spawn rails mem=1G cpu=50% cmd=/bin/sh" --sock /tmp/planb.sock
./bin/planb write /children/rails/ctl "spawn python mem=256M cpu=20% cmd=/usr/bin/python3" --sock /tmp/planb.sock
./bin/planb cat /children/rails/limits/available --sock /tmp/planb.sock
```
