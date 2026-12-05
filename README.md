# PlanB

A daemonless, recursive runtime built in Go that dissolves the boundary between operating system and application by combining **Plan 9's `9P2000` namespace philosophy** with **native Linux execution** (`Namespaces` + `cgroups v2` accounting + `overlayfs` + `pivot_root`).

## Architecture

- **Control Plane (Pure Plan 9):** Every running entity is a recursive **Universe** exposing a live `9P2000` control tree (`/cons`, `/ctl`, `/status`, `/usage`, `/sub/*`, `/srv/*`) mounted inside child Universes at `/mnt/univ`.
- **Execution Plane (Native Linux):** Executes unmodified Linux ELF binaries inside kernel namespaces (`CLONE_NEWNET` air-gapped by default with opt-in `--net host`, dropped Linux capabilities, `PR_SET_NO_NEW_PRIVS`, and pure-Go `seccomp-bpf`), dynamic `cgroups v2` accounting (`self` + descendants), and hermetic `overlayfs` + `pivot_root`.
- **Package Database (`internal/pkg`):** Pulls OCI image layers directly over HTTPS (`planb pull`) into `/var/db/planb/pkg/<pkg>/` with zero Docker daemon required.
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

## Quick Demo (Recursive `planb open` + Inherited Package RootFS)

```bash
# Pull Alpine directly into /var/db/planb/pkg/alpine
sudo ./bin/planb-linux-arm64 pull --as alpine alpine:latest

# Serve root Universe on /srv/planb
sudo ./bin/planb-linux-arm64 serve --name root &

# Open a networked Universe (--net host) or air-gapped sandbox (default --net none)
sudo ./bin/planb-linux-arm64 open --pkg alpine --net host uni1

# Inside uni1 (/mnt/univ), install any tool (e.g., apk add nano) and open it in an air-gapped child Universe:
apk add --no-cache nano
planb open nano
```

## Folder-as-Universe Dev Container (`planb init`)

```bash
# Make the current project directory the persistent Universe '/' (app files under /app)
mkdir my-app && cd my-app
sudo ./bin/planb-linux-arm64 init --pkg alpine --net host
sudo ./bin/planb-linux-arm64 open .

# Pack any Universe / project (or entrypoint inside it) into one standalone self-booting executable
sudo ./bin/planb-linux-arm64 pack ./app/myapp -o ./myapp-bin
```
