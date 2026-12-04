# lazygram Shortest Syntax Reference

This reference documents the `.lz` bot-source language. It covers route matching, Telegram API actions, inline replies, file uploads, and permission-gated native language blocks. Daemon deployment settings (credentials, TLS, polling/webhook mode, queues, retries, metrics, and resource limits) remain in TOML/CLI/environment configuration; they are not `.lz` statements.

## 1. Routes and replies

A route consists of an exact or named-argument pattern followed by a quoted reply, a method-free Telegram API route with positional values, or a named language block:

```lz
/ask "Hello"
```

Slash commands match that exact message payload. `text` matches non-command message text. `{text}` inserts the matched message/callback payload into an inline reply or API parameter. Quoted replies may contain escaped and multiline text:

```lz
/say "He said \"hello\""
/long "First line\nSecond line"
```

Command routes may capture whitespace-separated arguments with named placeholders. Each placeholder consumes one argument and can be reused in the reply or an API value:

```lz
/set {channel} "Configured {channel}"
```

The route above matches `/set @mychannel` and `/set -1001234567890`, but not `/set` without an argument or a command with extra arguments.

The built-in channel setup route accepts two quoted replies. It validates a public `@username` or private `-100...` ID, resolves the channel with `getChat`, verifies the bot with `getMe` and `getChatMember`, requires administrator status and `can_post_messages`, then persists the verified channel:

```lz
/set {channel} "Channel setup succeeded: {channel}" "Channel setup failed: {channel}"
```

The daemon performs this workflow and sends the second reply when validation, Telegram access, permissions, or persistence fails. The bot source remains shortest syntax only; no native-language block is required.

## 2. Telegram events and payload filters

Write Telegram event names directly. The event names currently decoded by the source runner are:

```text
message, edited_message, channel_post, edited_channel_post,
business_message, edited_business_message, callback_query,
inline_query, chosen_inline_result, shipping_query, pre_checkout_query,
my_chat_member, chat_member, chat_join_request, poll, poll_answer,
message_reaction, message_reaction_count, chat_boost, removed_chat_boost,
business_connection, purchased_paid_media, deleted_business_messages,
guest_message, widget_query, shared_widget_query, managed_bot,
subscription, stopped_message_generation
```

Examples:

```lz
shipping_query "Shipping query received"
poll_answer "Poll answer received"
```

An event name alone matches any payload for that event. To match a particular payload, append `:<payload>` to the event name:

Generic event payloads are extracted from a small set of fields such as `data`, `query`, `id`, `user_id`, `chat_id`, or `invoice_payload`; exact payload matching therefore depends on the Telegram update type. `text` applies to ordinary message text, not callback queries or slash commands. Route patterns are exact; there is no regex/glob or compound predicate language.

`event:` prefixes are not source syntax. Use the direct event-name form shown above.

## 3. Native language blocks

A language block may be the only bot handler, be selected by a route, or be combined with other blocks and routes. A file containing exactly one block and no routes acts as a catch-all; the block receives the incoming payload and its standard output becomes the response.

```lz
@lua bot {
local text = os.getenv("LAZYGRAM_TEXT") or ""
if text == "/start" then
  print("Welcome")
else
  print("You wrote: " .. text)
end
}

/buy go:pay
@go pay {
println!("payment logic")
}
```

The supported identifiers are `go`, `lua`, `rs`, `rb`, `py`, `cpp`, `js`, and `ts`. `py` is the Python identifier; `rs`, `rb`, `js`, and `ts` are the canonical short names. A named route target uses `language:name`; a one-block-only bot needs no route.

Native blocks provide the control flow, variables, and language libraries of their host language. They are not a second set of `.lz` statements, and block execution is deny-by-default. Grant a specific capability through the CLI or daemon configuration, for example:

```sh
lazygram --allow-block lua:bot examples/lua-bot.lz
```

Permission names use `block.<language>.<name>` (for example `block.go.pay`). Do not put grants or secrets in the source file.

### Dependencies

Declare external packages in a block header; dependencies are not inferred from imports:

```lz
@py bot requires httpx, requests {
print("ready")
}
```

```lz
@js bot requires grammy {
console.log("ready")
}
```

The runner provisions language-specific environments for the supported runtimes. Execution still requires the host toolchain/package manager and, where applicable, network access. `cpp` blocks are compiled using the configured host C++ toolchain.

## 4. Telegram API actions

Every method in the generated `ll-tg/api` schema has one canonical method-free route. The two update-bound responses use their event forms (`callback_query` and `inline_query`); the remaining methods use slash routes. Familiar actions use compact names such as `/photo`, `/edit`, and `/poll`; other routes are derived by removing a leading action verb when that route is unique. If removing the verb would collide with another method, the route keeps the full method as lowercase kebab-case. API method and parameter names are omitted from the shortest syntax; positional values follow the generated schema order. For `/location`, write latitude first and longitude second: `/location 16.8409 96.1735`.

```lz
/start "Replying in chat {chat_id}: {text}"
/photo "Photo" https://example.com/photo.jpg
/document "Manual" ./assets/manual.pdf
/location 16.8409 96.1735
/help "Help" HTML mute
/pin "Hello" HTML mute pin
/edit "Updated" 12345 7
/poll "Tea?" [Yes, No]
/updates
/reply "Reply to the incoming message"
/forward
/copy
/album [photo:https://example.com/a.jpg, video:BAACAg]
/welcome "Welcome" | photo:https://example.com/a.jpg "A photo"
text "You wrote: {text}"
callback_query "Received" alert
inline_query []
/webhook https://example.com/hook
/off
/send "Choose" [Yes:yes]
/ban 67890
/count 12345
```

For media shortcuts with a caption, the one canonical order is caption first, then media: `/photo "Photo" https://example.com/photo.jpg`. A media-first/caption-second spelling is rejected instead of being kept as a second equivalent syntax. Without a caption, supply only the media value. The typed media sequence after `|` uses its own compact form, such as `photo:https://example.com/a.jpg "A photo"`. Local paths are automatically treated as multipart uploads.

For a direct quoted reply or `/send`, append bare modifier words after the text—no commas, brackets, parentheses, method wrapper, or named parameter is needed. `HTML`, `MARKDOWN`, and `MARKDOWNV2` select the parse mode; `mute`/`silent`/`quiet` select notification suppression, and `unmute`/`notify` restore notifications. These modifiers, including `pin`, may appear in any order; for example, `/send "Hello" mute HTML pin` and `/send "Hello" pin mute HTML` mean the same thing. Modifier ordering is intentionally flexible. `pin` sends the message, reads its returned message ID, and then pins it; when combined with mute, the pin notification is also suppressed. The edit route takes updated text plus a chat identifier and message ID in either order. A chat identifier may be a numeric ID or an `@username`. If both identifiers are positive numbers, the larger is treated as the chat ID and the smaller as the message ID. For inline messages, `/edit "Updated" inline-message-id` treats the opaque second value as an inline-message ID. Reply, forward, and copy shortcuts use the current message context.

Regular message text is passed through unchanged, so Telegram HTML tags can be used directly by appending `HTML`:

```lz
/send "<b>Bold</b> <i>italic</i> <u>underline</u> <tg-spoiler>spoiler</tg-spoiler>" HTML
/send "<blockquote expandable>Five or more hidden lines</blockquote>" HTML
```

HTML also supports `<s>`/`<del>` for strikethrough, `<code>` and `<pre>` for code, `<a href="...">` for links and mentions, `<tg-time>` for date/time entities, and `<blockquote>` for quotations. See [Regular Message Formatting](Regular-Message-Formatting.md) for the complete MarkdownV2/HTML mapping and multiline examples.

Every generated API method can be invoked by its canonical method-free route. A route line never includes an API-method call or a `name=value` parameter assignment; the route and positional values determine the action. For example, `/poll "Tea?" [Yes, No]` sends a poll, while `/updates` retrieves updates. Bare positional values use the generated schema order, with route-specific inference for recognized forms. Object/array values are written as JSON values, not as named arguments.

Bare atoms, numbers, booleans, URLs, and JSON arrays/objects are accepted; quote text containing spaces or commas. For positional polls, simple bare option labels are automatically serialized as a Telegram string array.

```lz
/send "Choose" [Yes:yes, No:no]
```

On the canonical `/send` route, `[Label:callback, ...]` creates a one-row inline keyboard; each pair becomes a button. Quote a label or callback value if it contains spaces or commas. This shorthand avoids writing Telegram's `inline_keyboard`, `text`, and `callback_data` fields. For layouts the shorthand cannot express, JSON reply markup remains available. The album form builds mixed media from remote URLs or Telegram file IDs; supported entries are `photo`, `video`, `audio`, and `document`. Albums contain 2–10 entries. Photos and videos may be mixed; audio groups and document groups must each contain only their own type.

The reply shortcut sends text to the current chat and sets `reply_parameters.message_id` to the triggering message. Forward and copy shortcuts act on the triggering message in the current chat and require an update with a message ID and chat ID. A shorthand sequence uses `|`: the first quoted segment sends a message and later typed media segments accept `photo`, `video`, `audio`, or `document`. Calls execute in order and stop at the first API error. Quoted values may contain escaped characters or span multiple lines.

The parser validates inferred parameters and required arguments against the generated schema. Unknown methods, malformed values, excess positional arguments, and missing required parameters are errors. API validation diagnostics point to the route's source line. Explicit positional profiles are used for common actions; other routes follow the generated Telegram schema order.

### Complete route-name catalog

The generated API schema currently provides 192 slash routes plus the two event routes below. These are names only; the values after each route are positional, not named. The catalog is generated at build time from the authoritative external `ll-tg/api` schema and changes when that schema is refreshed; no API snapshot is checked into this repository.

```text
a: /album, /all-chat-messages, /all-forum-topic-messages, /all-general-forum-topic-messages, /all-message-reactions, /animation, /approve-chat-join-request, /approve-suggested-post, /audio, /available-gifts
b: /ban, /ban-chat-sender-chat, /business-account-bio, /business-account-gift, /business-account-gift-settings, /business-account-gifts, /business-account-name, /business-account-star-balance, /business-account-stars, /business-account-username, /business-connection, /business-message, /business-messages
c: callback_query, /chat-action, /chat-administrator-custom-title, /chat-administrators, /chat-description, /chat-gifts, /chat-join-request-query, /chat-join-request-web-app, /chat-member-tag, /chat-permissions, /chat-share-theme-backdrops, /chat-title, /chat-verification, /checklist, /close, /close-forum-topic, /close-general-forum-topic, /contact, /copy, /copy-messages, /count, /create-chat-invite-link, /create-chat-subscription-invite-link, /create-forum-topic, /custom-emoji-sticker-set-thumbnail, /custom-emoji-stickers
d: /decline-chat-join-request, /decline-suggested-post, /delete-chat-photo, /delete-chat-sticker-set, /delete-forum-topic, /delete-message-reaction, /delete-messages, /delete-my-commands, /delete-sticker-set, /delete-story, /dice, /document
e: /edit, /edit-chat-invite-link, /edit-chat-subscription-invite-link, /edit-forum-topic, /edit-general-forum-topic, /edit-message-live-location, /edit-story, /ephemeral-message, /ephemeral-message-caption, /ephemeral-message-media, /ephemeral-message-reply-markup, /ephemeral-message-text, /export-chat-invite-link
f: /file, /forum-topic-icon-stickers, /forward, /forward-messages
g: /game, /game-high-scores, /game-score, /get-chat, /get-chat-member, /get-chat-menu-button, /get-managed-bot-access-settings, /get-managed-bot-token, /get-my-commands, /get-my-default-administrator-rights, /get-my-description, /get-my-name, /get-my-short-description, /get-sticker-set, /gift-to-stars, /guest-query
h: /hide-general-forum-topic
i: inline_query, /invoice, /invoice-link
l: /leave-chat, /live-photo, /location
m: /me, /message, /message-caption, /message-checklist, /message-draft, /message-media, /message-reply-markup, /message-widget-data, /my-settings, /my-star-balance
n: /new-sticker-set
o: /off, /out
p: /paid-media, /passport-data-errors, /photo, /pin-chat-message, /poll, /post-story, /pre-checkout-query, /premium-subscription, /prepared-inline-message, /prepared-keyboard-button, /promote-chat-member
r: /remove-business-account-profile-photo, /remove-my-profile-photo, /reopen-forum-topic, /reopen-general-forum-topic, /replace-managed-bot-token, /repost-story, /restrict-chat-member, /revoke-chat-invite-link, /rich-message, /rich-message-draft
s: /send, /send-gift, /set-business-account-profile-photo, /set-chat-menu-button, /set-chat-photo, /set-chat-sticker-set, /set-managed-bot-access-settings, /set-message-reaction, /set-my-commands, /set-my-default-administrator-rights, /set-my-description, /set-my-name, /set-my-profile-photo, /set-my-short-description, /shared-widget, /shared-widget-data, /shipping-query, /star-payment, /star-transactions, /sticker, /sticker-emoji-list, /sticker-file, /sticker-from-set, /sticker-in-set, /sticker-keywords, /sticker-mask-position, /sticker-position-in-set, /sticker-set-thumbnail, /sticker-set-title, /sticker-to-set, /stop-message-live-location, /stop-poll
t: /transfer-gift
u: /unban-chat-member, /unban-chat-sender-chat, /unhide-general-forum-topic, /unique-gift, /unpin-chat-message, /updates, /upgrade-gift, /user, /user-chat-boosts, /user-emoji-status, /user-gifts, /user-personal-chat-messages, /user-profile-audios, /user-profile-photos, /user-star-subscription, /user-verification
v: /venue, /verify-chat, /video, /video-note, /voice
w: /web-app-query, /webhook, /webhook-info, /widget, /widget-query
```

The event response forms are limited to `callback_query "text" [alert]` and `inline_query [results]`. The inline result array is locally validated for 0–50 items; the Telegram method documentation requires the field and sets a maximum of 50 but states no minimum ([official method documentation](https://core.telegram.org/bots/api/methods/answerinlinequery.md)). An empty array is therefore accepted by the `.lz` validator.

### File uploads

Use a local media path to request multipart upload from the bot source directory.

Uploads require a configured runtime file root. Absolute paths, directory traversal, symlink escapes, non-regular files, and files larger than 16 MiB are rejected. A bare local path is not arbitrary filesystem access.

## 5. Placeholders

In daemon execution, `{text}` and other placeholders are expanded in inline replies and API parameter values using the current update context. Expansion happens once, in the Go daemon, after the Rust runtime returns the route result. If the incoming text itself contains text like `{chat_id}`, that inserted text is not scanned for another replacement. The standalone Rust VM returns the placeholder unchanged because it does not own Telegram update context.

Available fields include `{text}`, `{chat_id}`, `{callback_query_id}`, `{inline_query_id}`, `{shipping_query_id}`, `{pre_checkout_query_id}`, `{event_id}`, `{update_id}`, `{user_id}`, `{message_id}`, `{data}`, `{query}`, and `{invoice_payload}` when present in the update. For an event object with an `id`, the event-specific form such as `{poll_id}` is also available. A placeholder that is not present in the update produces an error. This is a bounded set of extracted scalar fields, not arbitrary nested JSON access; use a native language block for richer update inspection.

## 6. Built-in and compatibility aliases

Canonical short routes include `/send`, `/photo`, `/document`, `/location`, `/edit`, `/poll`, `/updates`, `/album`, `/reply`, `/forward`, `/copy`, `/webhook`, `/off`, `/ban`, and `/count`. Each generated API method has exactly one canonical route; route collisions fall back to the full lowercase kebab-case method route. Equivalent API method wrappers on their canonical route are rejected, so the short route is the only spelling for that operation. None of these API actions changes the daemon's polling/webhook mode.

The compatibility layer also exposes the documented `KeyboardButtonRequestUser`/`request_user` aliases at the Telegram object boundary. Callback and inline-query responses use the event shortcuts shown above; their update IDs are supplied from context.

## 7. Lua policy hooks (separate from `.lz`)

Lua policy is a separate daemon-side Lua program configured through runtime settings, not a `.lz` block or a `lazygram.*` lifecycle API. The supported hooks are ordinary top-level functions:

```lua
function transform(update)
  return update
end

function route(update)
  return { allow = true, priority = 0 }
end

function authorize(input)
  return input.capability == "telegram.receive"
end

function rate(input)
  return { allow = true, bucket = "telegram", cost = 1 }
end

function before_update(update)
  return { allow = true }
end
```

A configured policy may also define `render_rich(input)` and `feature_enabled(input)`. These are policy-manager hooks; they are not `.lz` route syntax and are not automatically applied to every route. The actual runtime policy contract is shown in [`examples/routing-policy.lua`](../examples/routing-policy.lua). Go remains authoritative for Telegram API validation, TLS, queueing, ACLs, and global rate limits.

## 8. Syntax rules and diagnostics

- Use one route pattern followed by one inline quoted reply, canonical method-free API action/sequence, or language-block target.
- Duplicate routes and duplicate language-block declarations are rejected.
- `event:` prefixes, `>`, `=>`, `route`, `handle`, and `on` are not `.lz` forms. Use the canonical method-free API route for each API operation; an equivalent method-call wrapper is rejected.
- API arguments use short positional values; methods and parameter assignments are inferred from the canonical route and generated schema order.
- API methods and parameter names are checked against the generated Telegram schema.
- Quoted strings support escapes and may span lines. Nested API calls and JSON values are delimited separately from strings.
- Language blocks require a supported language and name; extra header syntax must use `requires`.
- Native blocks require the matching permission.
- Unknown methods/parameters, malformed strings, unbalanced API parentheses, and unclosed language blocks produce diagnostics.

## 9. Complete example

The complete, compile-checked example is [`examples/shortest-syntax.lz`](../examples/shortest-syntax.lz). It demonstrates short routes and replies, inferred API parameters, callback and inline-query event handling, payload filtering, JSON parameters, context placeholders, local file uploads, and a permission-gated Go block.

Run it with:

```sh
lazygram examples/shortest-syntax.lz --allow-block go:pay
```
