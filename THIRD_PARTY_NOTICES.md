# Third-party notices

Socker bundles and builds on these open-source projects:

- **proot** (https://github.com/proot-me/proot) — v5.3.0 static binaries.
  GPL-2.0-or-later. Userspace rootfs isolation via ptrace.
- **cpulimit** (denji fork, https://github.com/denji/cpulimit) — GPL-2.0-or-later.
  Source vendored; bundled binaries are built from it. CPU-quota concept.
- **memlimit** (rmk40/memlimit) — MIT. Source vendored; bundled binaries are
  built from it. PSS-based process-group memory watchdog.
- **socker-rlimit / socker-bind-shim** — written for Socker, GPL-2.0-or-later / MIT.
- The Socker CLI itself — Go, MIT.

Upstream sources ship inside the release archives (helpers/ directory of the
source tree). Socker is an independent project and is not affiliated with
Docker Inc.
