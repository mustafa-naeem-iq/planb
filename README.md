# PlanB

A daemonless, recursive runtime built in Go that dissolves the boundary between operating system and application by combining **Plan 9's `9P2000` namespace philosophy** with **native Linux execution** (`Namespaces` + `cgroups v2` + `overlayfs` + `pivot_root`).

## Architecture

- **Control Plane (Pure Plan 9):** Every running entity is a recursive **Universe** exposing a live `9P2000` control tree (`/ctl`, `/status`, `/limits/*`, `/universes/*`, `/srv/*`).
- **Execution Plane (Native Linux):** Executes unmodified Linux ELF binaries inside kernel namespaces with hierarchical `cgroups v2` resource limits and hermetic `overlayfs` + `pivot_root` filesystems.
- **Hermetic Store (`internal/store`):** Pulls OCI image layers directly over HTTPS (`planb pull`) into `/var/lib/planb/store/<pkg>/` with zero Docker daemon required.
- **Cross-Platform Core:** Hierarchical resource allocator math, recursive Universe supervision, store/OCI unpacking, and the `9P2000` wire server/client are 100% pure Go and verified natively on both macOS and Linux.

## Build & Test

```bash
# Run full unit & integration test suite
go test -v -race ./...

# Build for local host
go build -o bin/planb ./cmd/planb

# Cross-compile static binary for Linux ARM64 (e.g., Lima VM on Apple Silicon)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/planb-linux-arm64 ./cmd/planb
```

## Quick Demo (Linux with Hermetic Python Package)

```bash
# Pull Python 3.12 directly into PlanB's hermetic store
sudo ./bin/planb-linux-arm64 pull --as python python:3.12-alpine

# Serve root Universe and mount its 9P2000 control tree natively
sudo ./bin/planb-linux-arm64 serve --name root --mem 256M --cpu 100% --sock /tmp/planb.sock &
sudo mount -t 9p -o trans=unix,version=9p2000,uname=planb /tmp/planb.sock /mnt/planb

# Spawn an isolated Python Universe via plain shell redirection
echo "spawn outer mem=128M cpu=50% pkg=python cmd=python3 -c '...'" > /mnt/planb/ctl
cat /mnt/planb/universes/outer/status

# Inside 'outer', code can spawn 'inner' by writing directly to /universe/ctl,
# and you can enter any running Universe interactively or with a command:
sudo ./bin/planb-linux-arm64 enter /universes/outer/universes/inner -- /bin/sh
```
