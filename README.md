# Socker 1.0.0

**Docker-compatible container system for rootless VPS.** Same commands, same
flags, same workflow as docker — but it runs on any non-root Linux VPS:
no root, no sudo, no systemd, no cgroups, no kernel networking.

Images come from the **Socker Hub** (`https://socker.shivambroog.bond`) only —
never from Docker Hub or any other registry.

---

## How it works (rootless engine)

| Concern | Docker | Socker (rootless) |
|---|---|---|
| Rootfs isolation | namespaces + overlayfs | **proot** (ptrace-based path virtualization, static binary bundled) |
| CPU limit `--cpus` | cgroups v2 | **native duty-cycler** in the supervisor (cpulimit algorithm: SIGSTOP/SIGCONT on the proot tracer) |
| Memory limit `--memory` | cgroups v2 | **memlimit** (bundled): PSS watchdog over the whole process group, kills with exit 137 like docker OOM |
| Disk limit `--disk` | storage driver quota | **ulimit -f** (RLIMIT_FSIZE, per-file cap) + total-usage watchdog (du-based) |
| Port publishing `-p` | iptables DNAT | **userspace TCP/UDP relay** + **bind-shim** (LD_PRELOAD) that remaps privileged container ports (80 -> 10080) transparently |
| pids limit | cgroups | ulimit -u (RLIMIT_NPROC — applies account-wide, warned) |
| Image format | OCI | `socker-manifest.json` + `rootfs.tar.gz` inside one tar (plain rootfs tars accepted like `docker import`) |

Everything installs under `~/.socker` — no root anywhere.

## Install (on the rootless VPS)

```sh
tar -xzf socker-1.0.0-linux-x86_64.tar.gz   # or -aarch64 for ARM VPS
cd socker-1.0.0-linux-x86_64
./install.sh
export PATH="$HOME/.local/bin:$PATH"
socker doctor          # verifies ptrace, binaries, hub reachability
```

Requirements: Linux x86_64 or aarch64, kernel with ptrace enabled (the
default everywhere; some hardened shared VPS may disable ptrace — `socker
doctor` tells you), bash/sh. **No root, no sudo, no python.**

## Quick start

```sh
socker search alpine                       # browse the Socker Hub catalog
socker pull shivam/alpine:3.21             # pull (anonymous, like docker)
socker run shivam/alpine:3.21 /bin/echo hello
socker run -d --name web -p 8080:80 shivam/nginx:latest
socker ps
socker logs -f web
socker exec -it web /bin/sh
socker stop web && socker rm web
```

## Resource limits (hard enforcement)

```sh
socker run -d --memory 512m --cpus 0.5 --disk 10g --name app shivam/java:21
socker stats
socker update --memory 1g app      # applied on next restart
```

- `--memory` breach -> container killed, exit code 137, `OOMKilled: true`
  in `socker inspect` (exactly like docker).
- `--cpus` -> measured CPU stays near the quota (duty-cycled).
- `--disk` -> any single file write above the cap fails with
  `File size limit exceeded` (ulimit -f semantics); total usage beyond the
  cap stops the container.
- `--ulimit nofile=1024` -> generic ulimit pass-through.

## Images: build, save, push

```sh
# Sockerfile — docker-parity instructions (FROM/RUN/COPY/ENV/WORKDIR/CMD/
# ENTRYPOINT/EXPOSE/LABEL/USER/VOLUME/STOPSIGNAL)
cat > Sockerfile <<'EOF'
FROM shivam/alpine:3.21
ENV APP_NAME=demo
WORKDIR /app
RUN apk add --no-cache python3
COPY app.py /app/
CMD ["python3", "/app/app.py"]
EXPOSE 8000/tcp
EOF
socker build -t shivam/myapp:1.0 .
socker run -d -p 8000:8000 shivam/myapp:1.0

socker save -o myapp.tar.gz shivam/myapp:1.0   # backup / transfer
socker load -i myapp.tar.gz
socker import rootfs.tar shivam/newimg:1.0     # plain rootfs tar

# publish to the hub (admin only — needs the hub publisher token):
SOCKER_HUB_ADMIN_TOKEN=... socker push shivam/myapp:1.0
# or store it once: socker login   (then just: socker push ...)
```

Admins upload images via the hub dashboard (`http://127.0.0.1:6767` on the
hub VPS) or the CLI push above. **Only images stored on the Socker Hub can
be pulled** — docker/OCI archives are rejected with a clear message.

## Userspace networking

Containers share the host network stack (the only option without root), so
apps inside bind directly like `--network host`. `socker run -p 8080:80`
adds a userspace relay: `client -> host:8080 -> relay -> container app`.

Privileged container ports are handled by the bundled **bind-shim**: when
an app inside the container binds port 80, the shim transparently remaps it
to 10080 and the relay forwards there. Works for all dynamic binaries
(glibc/musl); static binaries ignore LD_PRELOAD — socker warns and suggests
using `$PORT` / the remapped port instead.

For apps that honor environment variables, socker sets docker-style
`SOCKER_PORT_80_TCP=tcp://127.0.0.1:10080` and (single mapping)
`PORT=10080` inside the container.

## Command reference

`socker --help` lists everything. Fully implemented (docker parity):

pull push search login logout images rmi tag save load import export
commit history build run create start ps stop kill restart pause unpause
rm rename update wait exec attach logs inspect top stats port cp events
df version info doctor + `system df|prune`, `container prune`,
`image prune`.

Deliberate differences from docker (rootless reality):

- `hostname` inside containers reports the host kernel hostname (changing
  it needs root); `/etc/hostname`, `/etc/hosts` and `$HOSTNAME` are still
  container-scoped.
- `socker exec` processes are not covered by the memory/CPU watchers (they
  run outside the container session) — rlimits still apply.
- No `--restart` daemon across VPS reboots (no systemd): supervisors live
  per container; policies work while the VPS is up.
- Container rootfs is a private copy (no overlayfs without mount
  privileges) — `socker system df` shows real usage.
- CPU throttling needs the workload to make syscalls (every real server
  does); a pure `while true; do :; done` loop is the documented exception.
- A disk-limit breach may report exit code 255 through proot instead of
  153; the file is always capped exactly at the limit.

## Upgrading / uninstalling

```sh
rm -rf ~/.socker ~/.local/bin/socker     # full cleanup (state included)
```

## Source layout

```
cmd/socker/          CLI entrypoint (also hosts `socker supervisor` and the relay)
internal/store/      ~/.socker state, docker-like JSON, name generator
internal/imagefmt/   socker image format (manifest + rootfs), packing
internal/registry/   Socker Hub client (pull/push/catalog/token)
internal/engine/     proot chains, limits, userspace relay, supervisor, tty
internal/cli/        all docker-parity commands
helpers/             socker-rlimit.c, socker-bind-shim.c (+ vendored memlimit/cpulimit)
```

Build: `./build.sh` (needs Go 1.23+, gcc; arm64 helpers need the cross
toolchain — see scripts inside `build.sh`).

## License

MIT for Socker. Bundled upstream projects keep their licenses (see
THIRD_PARTY_NOTICES.md: proot/cpulimit GPL-2.0-or-later, memlimit MIT).
