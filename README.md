# PlanB

A daemonless, recursive runtime built in pure Go (`CGO_ENABLED=0`, zero external dependencies) that combines **Plan 9's `9P2000` namespace philosophy** with **native Linux execution** (`Namespaces` + `cgroups v2` + `overlayfs` + `pivot_root`).

## Architecture

- **Control Plane (`9P2000`):** Every running **Universe** exposes a live `9P2000` control tree (`/cons`, `/ctl`, `/status`, `/usage`, `/sub/*`, `/srv/*`) mounted inside Universes at `/mnt/univ`.
- **Execution Plane (Native Linux):** Executes unmodified Linux ELF binaries inside kernel namespaces (`--net host` by default with opt-in air-gapped `CLONE_NEWNET` via `--net none`), dropped Linux capabilities, `PR_SET_NO_NEW_PRIVS`, pure-Go `seccomp-bpf` (`arm64` & `amd64`), `cgroups v2` accounting, and hermetic `overlayfs` + `pivot_root`.
- **Package Database (`internal/pkg`):** Pulls OCI image layers directly over HTTPS (`planb pull`) into `/var/db/planb/pkg/<pkg>/` with no Docker daemon.
- **Standalone Packing (`internal/pack`):** Bundles a Universe rootfs and entrypoint into a single self-booting executable (`PLANBPK1`).

## Install & Build

```bash
# Install CLI directly
go install github.com/mustafa-naeem-iq/planb/cmd/planb@latest

# Run full test suite
go test -race ./...

# Cross-compile static Linux binaries
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/planb-linux-arm64 ./cmd/planb
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/planb-linux-amd64 ./cmd/planb
```

## Usage

### Pull, Serve & Recursive `planb open`

```bash
# Pull an OCI rootfs into /var/db/planb/pkg/alpine
sudo planb pull --as alpine alpine:latest

# Serve root Universe on /srv/planb
sudo planb serve --name root &

# Open a Universe (uses host net by default; pass --net none for air-gapped sandbox)
sudo planb open --pkg alpine uni1

# Inside uni1, spawn a child Universe inheriting uni1's rootfs
planb open /bin/sh
```

### Folder-as-Universe (`planb open` / `planb init`)

`planb init` is an alias for `planb open`: opening any uninitialized directory auto-initializes `.planb` + `app/` and opens it immediately.

```bash
mkdir myapp && cd myapp
sudo planb open --pkg alpine     # or: sudo planb init --pkg alpine
```

### Standalone Binaries (`planb pack` & `planb open <binary>`)

```bash
# Pack a project / entrypoint into a standalone executable (defaults to ./<universe>.univ)
sudo planb pack ~/myapp/app/myapp

# Run the packed entrypoint directly inside its isolated Universe
sudo ./myapp.univ

# Open an interactive /bin/sh inside any packed binary
sudo planb open ./myapp.univ
```

## License

[MIT](LICENSE)
