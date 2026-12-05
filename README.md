# PlanB

A daemonless, recursive runtime built in Go that dissolves the boundary between operating system and application by combining **Plan 9's `9P2000` namespace philosophy** with **native Linux execution** (`Namespaces` + `cgroups v2` accounting + `overlayfs` + `pivot_root`).

## Architecture

- **Control Plane (Pure Plan 9):** Every running entity is a recursive **Universe** exposing a live `9P2000` control tree (`/ctl`, `/status`, `/usage`, `/universes/*`, `/srv/*`).
- **Execution Plane (Native Linux):** Executes unmodified Linux ELF binaries inside kernel namespaces (`CLONE_NEWNET` air-gapped by default with opt-in `--net host`, dropped Linux capabilities, `PR_SET_NO_NEW_PRIVS`, and pure-Go `seccomp-bpf`), dynamic `cgroups v2` accounting (`self` + descendants), and hermetic `overlayfs` + `pivot_root`.
- **Hermetic Store (`internal/store`):** Pulls OCI image layers directly over HTTPS (`planb pull`) into `/var/lib/planb/store/<pkg>/` with zero Docker daemon required.
- **Cross-Platform Core:** Recursive Universe supervision, store/OCI unpacking, and the `9P2000` wire server/client are 100% pure Go and verified natively on both macOS and Linux.

## Build & Test

```bash
# Run full unit & integration test suite
go test -v -race ./...

# Build for local host
go build -o bin/planb ./cmd/planb

# Cross-compile static binary for Linux ARM64 (e.g., Lima VM on Apple Silicon)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/planb-linux-arm64 ./cmd/planb
```

## Quick Demo (Recursive `planb open` + Inherited Store Packages)

```bash
# Pull Python 3.12 directly into PlanB's hermetic store
sudo ./bin/planb-linux-arm64 pull --as python python:3.12-alpine

# Serve root Universe
sudo ./bin/planb-linux-arm64 serve --name root --sock /tmp/planb.sock &

# Open a networked Universe (--net host) or air-gapped sandbox (default --net none)
sudo ./bin/planb-linux-arm64 open --pkg python --net host uni1

# Inside uni1, install any tool (e.g., apk add nano) and open it in an air-gapped child Universe:
apk add --no-cache nano
planb open nano
```

## Folder-as-Universe Dev Container (`planb init`)

```bash
# Make the current project directory the persistent Universe '/' (app files under /app)
mkdir my-app && cd my-app
sudo ./bin/planb-linux-arm64 init --pkg alpine --net host
sudo ./bin/planb-linux-arm64 open .
```
