# lazygram

**lazygram** is an import-free Telegram bot framework. Write routes in the `.lz` format and run them with the bundled runtime.

## Installation

Install the current Go source from the `main` branch:

```sh
go install github.com/ll-tg/lazygram@main
```

The repository includes the generated Telegram API catalog and protobuf
bindings needed by the Go and Rust runtimes. A source build only needs the
normal Go/Rust toolchains; `protoc` is required only when changing
`proto/lazygram.proto` and regenerating the bindings.

```sh
git clone https://github.com/ll-tg/lazygram.git
cd lazygram
cargo install --path crates/lazygram-cli
```

## Build

For Go protobuf generation, install the pinned generator plugins and make sure
their install directory is on `PATH`:

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1
protoc-gen-go --version
protoc-gen-go-grpc --version
```

The Rust workspace is validated with Rust 1.100.1. The commands below fetch the
authoritative `ll-tg/api` schema at build time, generate ignored build artifacts,
and generate the protobuf bindings.

```sh
go run ./cmd/lazygram-tools generate
protoc --go_out=. --go_opt=module=github.com/ll-tg/lazygram \
  --go-grpc_out=. --go-grpc_opt=module=github.com/ll-tg/lazygram \
  proto/lazygram.proto
cargo build --release --manifest-path crates/Cargo.toml
```

## Write a bot

Create `bot.lz`:

```lz
/hello "Hello!"
/help "Use /start to begin."
text "You wrote: {text}"
```

Run it with the Rust runtime:

```sh
cargo run -p lazygram --manifest-path crates/Cargo.toml -- bot.lz
```

## Run the daemon

Set a Telegram token and start the Go daemon with a Rust runner:

```sh
export TELEGRAM_BOT_TOKEN="your-token"

cargo build --release --manifest-path crates/Cargo.toml
go run ./cmd/lazygram \
  -source bot.lz \
  -runner ./crates/target/release/lazygram \
  -token "$TELEGRAM_BOT_TOKEN" \
  -cert certs/server.crt \
  -key certs/server.key \
  -ca certs/ca.crt
```

A TOML configuration file can be used instead of flags. See config.toml.example.

## Routes and Telegram actions

```lz
/start "Welcome"
/photo "Photo" https://example.com/photo.jpg
/document "Manual" ./assets/manual.pdf
/location 16.8409 96.1735
/help "Help" HTML mute
/pin "Hello" HTML mute pin
/edit "Updated" 12345 7
/poll "Tea?" [Yes, No]
/updates
/reply "Threaded reply"
/forward
/copy
/album [photo:https://example.com/a.jpg, video:BAACAg]
/welcome "Welcome" | photo:https://example.com/a.jpg "A photo"
text "Echo: {text}"
callback_query "Received"
inline_query []
/webhook https://example.com/hook
/off
/send "Choose" [Yes:yes]
/ban 67890
/count 12345
```

These are the canonical short forms: every generated Telegram API method has
one method-free route, and positional values infer its parameters. API method
wrappers and `name=value` arguments are not route syntax. `/poll` sends a poll;
`/updates` retrieves updates. For media with a caption, use caption first and
media second; the reversed form is rejected. `HTML`, `MARKDOWN`, `mute`, and
`pin` are order-independent message modifiers. A one-row inline keyboard uses
`/send "Choose" [Yes:yes]` and needs no Telegram JSON field names. Reply, forward, and copy
shortcuts act on the incoming message, and `|` sequences welcome text with
typed media. Albums accept mixed media subject to Telegram's type/size limits.
Callback and inline-query answers keep their event forms
(`callback_query "Received"` and `inline_query []`). Other method routes remove
the leading action verb when that stays unique; collisions keep the full
lowercase kebab-case route. Legacy separators and prefixes are rejected.

The channel post bot uses `/post` for formatted channel posts. After `/set` has
verified a channel, `/post "<b>Title</b> <a href=\"https://example.com\">Link</a>" HTML`
sends to that configured channel and passes the HTML through to Telegram.
See [`docs/Regular-Message-Formatting.md`](docs/Regular-Message-Formatting.md)
for the complete HTML and MarkdownV2 examples.

Shortest syntax leaves out API method and parameter names; values use the
method's positional order. For `/location`, that order is latitude then
longitude: `/location 16.8409 96.1735`.

`>`, `=>`, `route`, `handle`, `on`, and `event:` prefixes are not part of the
`.lz` syntax. API values also accept bare atoms, booleans, numbers,
URLs, local media paths, and JSON arrays/objects. Route placeholders are expanded
once by the daemon, so inserted user text is not scanned again. Native blocks use only `go`, `lua`, `rs`, `rb`, `py`, `cpp`,
`js`, and `ts` as language names.

See Shortest-Syntax.md for the complete syntax reference.

## Native language blocks

`.lz` supports normal routes, a complete bot written in one language block,
and multiple language blocks selected by routes.

A file containing exactly one block is a catch-all bot. Its standard output is
used as the reply:

```lz
@lua bot {
  local text = os.getenv("LAZYGRAM_TEXT") or ""
  if text == "/start" then
    print("Welcome!")
  else
    print("Echo: " .. text)
  end
}
```

Run it with the matching permission:

```sh
lazygram --allow-block lua:bot examples/lua-bot.lz
```

The block-only form also supports `go`, `rs`, `rb`, `py`, `cpp`, `js`, and
`ts`. To mix languages with `.lz` routes, name each block and select it from a
route:

```lz
/start lua:welcome
/game lua:game

@lua game {
  print("game-hook")
}

@lua welcome {
  print("Welcome from Lua")
}
```

External dependencies can be declared on a block with `requires`:

```lz
@lua bot requires lua-tg {
  -- use the declared dependency here
  print("ready")
}
```

The block runtime exposes the current text as `LAZYGRAM_TEXT` and forwards the
configured bot token as `LAZYGRAM_BOT_TOKEN`, so a declared library can be used
inside the block without adding an import to the `.lz` file itself.

Native blocks are disabled by default; grant only the blocks the bot needs with
permissions or `--allow-block`. A block-only file must contain exactly one
block; use explicit routes when combining multiple blocks.

## Lua policy

Use a Lua policy file for reloadable routing, authorization, rate, or message rules. An example is available at routing-policy.lua.

```toml
[security]
lua_policy_path = "examples/routing-policy.lua"
```

Validate a policy without starting the daemon:

```sh
go run ./cmd/lazygram-tools policy-check \
  --policy examples/routing-policy.lua \
  --input update.json
```

Lua policies run in a restricted environment. They can narrow decisions but cannot bypass the daemon's access controls, limits, or transport validation.

## Configuration and deployment

The example configuration covers webhook mode, polling mode, TLS, queue storage, retries, and metrics. Keep the bot token and private keys outside source files.

For a systemd deployment:

```sh
go run ./cmd/lazygram-tools systemd-install

go run ./cmd/lazygram-tools systemd-rolling-deploy /path/to/new/lazygramd

go run ./cmd/lazygram-tools systemd-tls-renew /path/to/fullchain.pem /path/to/privkey.pem
```

`systemd-install` installs a sample `/etc/lazygram/config.toml` and
`/etc/lazygram/bot.env`. Edit both files and install the configured TLS
certificates before starting the service. An optional absolute prefix argument
changes the binary paths used by the service unit.

The daemon provides `/healthz` and `/readyz` endpoints on its configured listener.

## Validation

```sh
go run ./cmd/lazygram-tools check-toolchain
go run ./cmd/lazygram-tools check-api
go run ./cmd/lazygram-tools generate
protoc --go_out=. --go_opt=module=github.com/ll-tg/lazygram \
  --go-grpc_out=. --go-grpc_opt=module=github.com/ll-tg/lazygram \
  proto/lazygram.proto
go test ./...
cargo test --workspace --manifest-path crates/Cargo.toml
cargo check --workspace --manifest-path crates/Cargo.toml
go build ./...
go vet ./...
go run ./cmd/lazygram-tools policy-check \
  --policy examples/routing-policy.lua \
  --input update.json
```

## Repository layout

```text
cmd/       Go daemon and maintenance commands
crates/    Rust runtime and CLI
lazygram/  Go framework packages
examples/  Example bots and Lua policies
configs/   Configuration templates
proto/     Internal protocol definition
gen/       Generated protocol bindings
docs/      Detailed syntax and operational guides
```

See Shortest-Syntax.md for syntax details and Platform-Support.md for supported environments.

## Clean checkout build

Telegram API generated artifacts are ignored build outputs. On a fresh checkout, run `go run ./cmd/lazygram-tools generate` before `go test ./...`, `go build ./...`, `cargo test --workspace --manifest-path crates/Cargo.toml`, or `cargo install --path crates/lazygram-cli`. The generator fetches the authoritative `ll-tg/api` schema at build time; the schema is not stored in this repository.

Create the CA, server certificate, and private key required by the daemon before using `-ca`, `-cert`, and `-key`. The root installer builds and installs `lazygramd` and `lazygram-runner` under the user-local installation prefix. Third-party notices are recorded in `Third-Party-Notices.md`.
