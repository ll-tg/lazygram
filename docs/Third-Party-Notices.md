# lazygram Third-Party Notices

This file records third-party software used by the lazygram source tree and build workflow. lazygram project code is kept separate from third-party code. Each package remains subject to its upstream license and notice requirements.

## 1. Project-owned and external code

- lazygram Go, Rust, Lua policy integration, `.lz` parser/compiler, and deployment subcommands are project code.
- Telegram Bot API schema data is fetched from `ll-tg/api` at build time. `api.json` and `api.min.json` are not stored in lazygram archives.
- Files under `gen/lazygram/` are protobuf bindings generated from the project-owned `proto/lazygram.proto`; they are not Telegram API schema files.
- `Cargo.lock` and `go.sum` contain dependency resolution and checksum metadata, not vendored third-party source.

## 2. Direct Go dependencies

| Package | Use | License and source |
|---|---|---|
| `github.com/pelletier/go-toml/v2` | TOML configuration parsing | MIT — https://github.com/pelletier/go-toml |
| `google.golang.org/grpc` | Internal protobuf/gRPC bridge and mTLS transport | Apache-2.0 — https://github.com/grpc/grpc-go |
| `google.golang.org/protobuf` | Protobuf messages and generated bindings | BSD-3-Clause — https://github.com/protocolbuffers/protobuf-go |
| `github.com/yuin/gopher-lua` | Isolated embedded Lua policy VM | MIT — https://github.com/yuin/gopher-lua |

The current Go dependency versions are pinned by `go.mod` and `go.sum`. The current security scan uses gRPC `v1.83.2` and `golang.org/x/net v0.60.0`, which address the previously reported Go HTTP/2 and gRPC advisories.

## 3. Go transitive dependencies

| Package family | Use | License and source |
|---|---|---|
| `golang.org/x/net` | Network and TLS-related Go support | BSD-3-Clause — https://go.googlesource.com/net/ |
| `golang.org/x/sys` | OS and system calls | BSD-3-Clause — https://go.googlesource.com/sys/ |
| `golang.org/x/text` | Unicode and text support | BSD-3-Clause — https://go.googlesource.com/text/ |
| `google.golang.org/genproto` | Generated Google API/protobuf types used transitively | BSD-3-Clause — https://github.com/googleapis/go-genproto |

The exact resolved versions and checksums are recorded in `go.sum`.

## 4. Direct Rust dependencies

The Rust workspace manifest is `crates/Cargo.toml`; exact resolved versions are pinned in `crates/Cargo.lock`.

| Crate | Use | License and source |
|---|---|---|
| `prost` | Protobuf encoding and decoding | Apache-2.0 OR MIT — https://github.com/tokio-rs/prost |
| `tonic` | Rust gRPC client and transport | MIT — https://github.com/hyperium/tonic |
| `tonic-build` | Rust gRPC/protobuf build generation | MIT — https://github.com/hyperium/tonic |
| `tokio` | Async runtime for CLI and bridge | MIT — https://github.com/tokio-rs/tokio |
| `libc` | Native OS limits and low-level integration | MIT OR Apache-2.0 — https://github.com/rust-lang/libc |

The dependency tree also contains transitive crates such as `prost-build`, `hyper`, `http`, `rustls`, `ring`, `bytes`, `serde`, `futures`, `tower`, `axum`, `regex`, and `tempfile`. `crates/Cargo.lock` is authoritative for the exact package list and checksums.

`cargo audit` currently reports `rustls-pemfile 2.2.0` as unmaintained (`RUSTSEC-2025-0134`). It is a transitive dependency of the pinned `tonic` release and RustSec reports no fixed upgrade. This is a maintenance warning, not a known vulnerability advisory; it should be revisited when the tonic TLS dependency chain provides a supported replacement.

## 5. Build-time tools

These tools are host-provided build or validation tools and are not redistributed as third-party source in the lazygram archive.

| Tool | Use | Upstream |
|---|---|---|
| Go 1.27.4 | Go daemon, transport, and tools | https://go.dev/ |
| Rust 1.100.1 / Cargo | Rust workspace, compiler, VM, and bridge | https://www.rust-lang.org/ |
| Lua 5.5.1 | Native Lua blocks and Lua runtime path | https://www.lua.org/ |
| `protoc` | Protobuf code generation | https://github.com/protocolbuffers/protobuf |
| `protoc-gen-go` 1.36.11 | Go protobuf bindings | https://github.com/protocolbuffers/protobuf-go |
| `protoc-gen-go-grpc` 1.5.1 | Go gRPC bindings | https://github.com/grpc/grpc-go |
| Node.js/npm | JavaScript/TypeScript blocks and declared dependencies | https://nodejs.org/ |
| Python/pip | Python blocks and declared dependencies | https://www.python.org/ |
| Ruby/Bundler or RubyGems | Ruby blocks and declared dependencies | https://www.ruby-lang.org/ |
| g++/`pkg-config` | C++ blocks and declared native packages | https://gcc.gnu.org/ / https://www.freedesktop.org/wiki/Software/pkg-config/ |
| LuaRocks | Declared Lua dependencies | https://luarocks.org/ |

Native language runtimes and packages remain host/developer-provided; lazygram does not redistribute their binaries.

## 6. Telegram and schema attribution

- Telegram Bot API documentation: https://core.telegram.org/bots/api
- Telegram Bot API changelog: https://core.telegram.org/bots/api-changelog
- External machine-readable schema source: https://github.com/ll-tg/api

`ll-tg/api` is treated as an external source of truth. lazygram does not modify that repository, push to it, or vendor its JSON files. Telegram-documented legacy method/type/field aliases are maintained separately in lazygram's compatibility layer.

## 7. Declared bot-developer dependencies

`.lz` language blocks may declare their own external dependencies with `requires`. Those packages are not bundled into lazygram and are not covered by this fixed project notice. The bot developer is responsible for selecting versions, reviewing licenses and transitive dependencies, complying with attribution/source-distribution requirements, and ensuring that the deployment environment permits installation.

lazygram does not guess dependencies from imports and does not provide a plugin marketplace or third-party extension registry.

## 8. License compliance and audit

This notice is an attribution index, not a replacement for the full license text of every dependency. For releases that redistribute compiled binaries or a complete dependency bundle, generate and review a version-specific dependency report:

```sh
go list -m all
go version -m ./lazygramd
cargo tree --manifest-path crates/Cargo.toml
make security-audit
```

Retain the applicable upstream license and notice texts required by each dependency. The authoritative dependency pin files are `go.mod`, `go.sum`, `crates/Cargo.toml`, and `crates/Cargo.lock`.
