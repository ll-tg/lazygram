# Platform Support and Validation Status

## Current validation status

The following checks were completed in the Manus Linux sandbox during this audit:

- Go 1.27.4
- Rust 1.100.1
- `protoc` 3.21.12, `protoc-gen-go` 1.36.11, and `protoc-gen-go-grpc` 1.5.1
- Go tests, race tests, normal/race builds, and `go vet`
- Rust workspace formatting check, tests (4 CLI and 48 core tests), `cargo check`, and Clippy with warnings denied
- Protobuf generation and live API schema validation (194 methods, 426 types, 997 parameters)

The embedded Go Lua-policy runtime was exercised by its tests. The external `lua5.5` 5.5.1 executable is not installed in this sandbox, so the declared toolchain preflight and the complete private release gate have **not** passed.

## Not yet tested

The named `stability-smoke`, `crash-recovery-smoke`, `test-language-isolation`, `security-audit`, and full `release-gate` commands were not run as standalone checks in this audit. Windows and macOS have **not yet been tested** in this environment. A successful set of Linux unit/build checks must not be interpreted as Windows or macOS certification.

A real VPS deployment has also not yet been executed. The repository contains systemd, TLS renewal, rolling deployment, health/readiness, and durable queue helpers, but those require an actual Linux host and deployment permissions for final validation.

## Platform expectations

| Area | Linux | Windows | macOS |
|---|---|---|---|
| Go daemon and API client | Tested in sandbox | Not tested | Not tested |
| Rust parser/compiler/VM | Tested in sandbox | Not tested | Not tested |
| Rust↔Go protobuf/gRPC mTLS | Local checks passed | Not tested | Not tested |
| Lua policy runtime | Tested in sandbox | Not tested | Not tested |
| Native process limits | Linux-specific implementation tested | Different implementation required | Different implementation required |
| User/mount/PID namespace isolation | Linux-specific | Not available through the same path | Not available through the same path |
| `timeout`, `g++`, `pkg-config` runner dependencies | Linux path tested where installed | Not tested | Not tested |
| systemd deployment | Not run on a real VPS | Not applicable | Not applicable |

## Important limitation

Native-language blocks use operating-system process controls. The strongest isolation path is Linux-specific. Windows and macOS may require a reduced-isolation runner or a host-provided compatibility layer for process limits, compilers, package managers, and signal handling.

Until Windows and macOS CI/manual validation is completed, the release should be described as a **Linux-validated private release candidate**, not as a cross-platform production-certified release.

## Recommended validation before cross-platform release

1. Run the complete Go build/vet and Rust check suite on Windows and macOS.
2. Run the eight-language isolation fixture on both operating systems.
3. Verify Node.js, Python, Ruby, Lua/LuaRocks, C++, and Rust dependency installation paths.
4. Verify timeout, output, process-count, file-descriptor, and memory-limit behavior.
5. Verify path handling, signal handling, temporary-directory cleanup, and graceful shutdown.
6. Run the gRPC mTLS bridge example and webhook/polling smoke checks.
7. Record OS, architecture, compiler/runtime versions, and known limitations in the release notes.
