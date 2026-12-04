//! lazygram Rust compiler, verifier, and deterministic bytecode VM.
use std::collections::{HashMap, VecDeque};

mod api_schema {
    include!(concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/generated/api_methods.rs"
    ));
}

mod compat;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Token {
    Route(String, String),
    BlockStart(String, String),
    BlockEnd,
    Text(String),
    Ident(String),
    Arrow,
    Newline,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Route {
    pub pattern: String,
    pub target: Target,
    pub reply: String,
    pub line: usize,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Target {
    Inline(String),
    Block {
        language: String,
        name: String,
    },
    Api {
        method: String,
        params: Vec<(String, String)>,
    },
    Batch(Vec<(String, Vec<(String, String)>)>),
    ChannelSetup {
        channel: String,
        success: String,
        error: String,
    },
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Block {
    pub language: String,
    pub name: String,
    pub dependencies: Vec<String>,
    pub source: String,
    pub line: usize,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Program {
    pub routes: Vec<Route>,
    pub blocks: Vec<Block>,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Diagnostic {
    pub line: usize,
    pub message: String,
}

/// Normalize a Telegram type name through lazygram's compatibility layer.
/// The canonical ll-tg/api schema remains unchanged.
pub fn normalize_telegram_type_name(name: &str) -> &str {
    compat::type_name(name)
}

/// Normalize a documented legacy Telegram object field.
pub fn normalize_telegram_field_name<'a>(owner: &str, name: &'a str) -> (&'a str, bool) {
    compat::field(owner, name)
}

pub fn parse(source: &str) -> Result<Program, Vec<Diagnostic>> {
    let mut routes = Vec::new();
    let mut blocks = Vec::new();
    let mut errors = Vec::new();
    let lines: Vec<&str> = source.lines().collect();
    let mut i = 0;
    while i < lines.len() {
        let raw = lines[i].trim();
        let line = i + 1;
        if raw.is_empty() || raw.starts_with("//") {
            i += 1;
            continue;
        }
        if raw.starts_with('@') {
            let declaration = lines[i];
            let Some(open) = find_unquoted(declaration, '{') else {
                errors.push(Diagnostic {
                    line,
                    message: "block must be @language name [requires package, ...] {".into(),
                });
                i += 1;
                continue;
            };
            let head = declaration[..open].trim();
            let parts: Vec<&str> = head.split_whitespace().collect();
            if parts.len() < 2 || !parts[0].starts_with('@') {
                errors.push(Diagnostic {
                    line,
                    message: "block must be @language name [requires package, ...] {".into(),
                });
                i += 1;
                continue;
            }
            let language = parts[0].strip_prefix('@').unwrap_or_default();
            if !matches!(
                language,
                "go" | "lua" | "rs" | "rb" | "py" | "cpp" | "js" | "ts"
            ) {
                errors.push(Diagnostic {
                    line,
                    message: format!(
                        "unsupported language block: {language}; supported names are go, lua, rs, rb, py, cpp, js, ts"
                    ),
                });
                i += 1;
                continue;
            }
            let name = parts[1];
            let suffix = head[parts[0].len() + 1 + name.len()..].trim();
            let dependencies = if suffix.is_empty() {
                Vec::new()
            } else {
                match parse_dependencies(suffix) {
                    Some(dependencies) => dependencies,
                    None => {
                        errors.push(Diagnostic {
                            line,
                            message: "block dependencies must use requires package, package".into(),
                        });
                        i += 1;
                        continue;
                    }
                }
            };
            let (source_text, next, closed) = collect_block(&lines, i, open);
            if !closed {
                errors.push(Diagnostic {
                    line,
                    message: "unterminated block".into(),
                });
                break;
            }
            if blocks
                .iter()
                .any(|block: &Block| block.language == language && block.name == name)
            {
                errors.push(Diagnostic {
                    line,
                    message: format!("duplicate block declaration: {language}:{name}"),
                });
            }
            blocks.push(Block {
                language: language.to_owned(),
                name: name.to_owned(),
                dependencies,
                source: source_text,
                line,
            });
            i = next;
            continue;
        }
        let (route_raw, next) = collect_statement(&lines, i);
        let route_raw = route_raw.trim();
        if find_unquoted(route_raw, '>').is_some() {
            errors.push(Diagnostic {
                line,
                message: "the > and => separators are removed; use a shortest route form, a non-duplicative API action, or /route language:name".into(),
            });
            i = next;
            continue;
        }
        if let Some((pattern, target, reply)) = parse_compact_action_route(route_raw) {
            if pattern.starts_with("event:") {
                errors.push(Diagnostic {
                    line,
                    message: "event: prefixes are removed; use the event name directly".into(),
                });
                i = next;
                continue;
            }
            if routes.iter().any(|route: &Route| route.pattern == pattern) {
                errors.push(Diagnostic {
                    line,
                    message: format!("duplicate route: {pattern}"),
                });
            }
            routes.push(Route {
                pattern,
                target,
                reply,
                line,
            });
            i = next;
            continue;
        }
        if let Some(open) = find_unquoted(route_raw, '"') {
            let raw_pattern = route_raw[..open].trim();
            let pattern = normalize_pattern(raw_pattern);
            if !raw_pattern.is_empty()
                && raw_pattern == pattern
                && is_valid_route_pattern(&pattern)
                && !pattern.is_empty()
            {
                if pattern.starts_with("event:") {
                    errors.push(Diagnostic {
                        line,
                        message: "event: prefixes are removed; use the event name directly".into(),
                    });
                    i = next;
                    continue;
                }
                if pattern == "/set {channel}" {
                    if let Some(target) = parse_channel_setup_target(route_raw[open..].trim()) {
                        routes.push(Route {
                            pattern,
                            target,
                            reply: String::new(),
                            line,
                        });
                        i = next;
                        continue;
                    }
                }
                if pattern == "/richpost" {
                    if let Some((rich_html, options, pin)) = parse_reply_suffix(route_raw[open..].trim()) {
                        if options.is_empty() && !pin {
                            let params = vec![
                                (
                                    "rich_message".into(),
                                    format!(r#"{{"html":{}}}"#, json_quote(&rich_html)),
                                ),
                                ("chat_id".into(), "{configured_channel_id}".into()),
                            ];
                            routes.push(Route {
                                pattern,
                                target: Target::Api {
                                    method: "sendRichMessage".into(),
                                    params,
                                },
                                reply: String::new(),
                                line,
                            });
                            i = next;
                            continue;
                        }
                    }
                }
                if let Some((reply, options, pin)) = parse_reply_suffix(route_raw[open..].trim()) {
                    if routes.iter().any(|route: &Route| route.pattern == pattern) {
                        errors.push(Diagnostic {
                            line,
                            message: format!("duplicate route: {pattern}"),
                        });
                    }
                    let (target, reply) = if options.is_empty() && !pin {
                        (Target::Inline("reply".into()), reply)
                    } else {
                        let mut params = vec![("text".into(), reply)];
                        params.extend(options);
                        if pattern == "/post" {
                            params.push(("chat_id".into(), "{configured_channel_id}".into()));
                        }
                        if pin {
                            let mut pin_params =
                                vec![("message_id".into(), "{last_message_id}".into())];
                            if let Some((_, notification)) = params
                                .iter()
                                .find(|(name, _)| name == "disable_notification")
                            {
                                pin_params
                                    .push(("disable_notification".into(), notification.clone()));
                            }
                            (
                                Target::Batch(vec![
                                    ("sendMessage".into(), params),
                                    ("pinChatMessage".into(), pin_params),
                                ]),
                                String::new(),
                            )
                        } else {
                            (
                                Target::Api {
                                    method: "sendMessage".into(),
                                    params,
                                },
                                String::new(),
                            )
                        }
                    };
                    routes.push(Route {
                        pattern,
                        target,
                        reply,
                        line,
                    });
                    i = next;
                    continue;
                }
            }
        }
        errors.push(Diagnostic {
            line,
            message: "expected route or language block".into(),
        });
        i = next;
    }
    if errors.is_empty() {
        Ok(Program { routes, blocks })
    } else {
        Err(errors)
    }
}

type ParsedReplySuffix = (String, Vec<(String, String)>, bool);

fn parse_channel_setup_target(action: &str) -> Option<Target> {
    let (success, rest) = parse_quoted_prefix(action)?;
    let success = parse_quoted_value(&success)?;
    let (error, rest) = parse_quoted_prefix(rest.trim())?;
    let error = parse_quoted_value(&error)?;
    if !rest.trim().is_empty() {
        return None;
    }
    Some(Target::ChannelSetup {
        channel: "{channel}".into(),
        success,
        error,
    })
}

fn parse_reply_suffix(value: &str) -> Option<ParsedReplySuffix> {
    let value = value.trim();
    if !value.starts_with('"') {
        return None;
    }
    let mut escaped = false;
    let mut closing_quote = None;
    for (index, ch) in value.char_indices().skip(1) {
        if escaped {
            escaped = false;
        } else if ch == '\\' {
            escaped = true;
        } else if ch == '"' {
            closing_quote = Some(index);
            break;
        }
    }
    let closing_quote = closing_quote?;
    let reply = parse_quoted_value(&value[..=closing_quote])?;
    let suffix = value[closing_quote + 1..].trim();
    if suffix.is_empty() {
        return Some((reply, Vec::new(), false));
    }
    let suffix = suffix.strip_prefix(',').map(str::trim).unwrap_or(suffix);
    if suffix.starts_with('[') {
        if let Some(markup) = parse_short_inline_keyboard(suffix) {
            return Some((reply, vec![("reply_markup".into(), markup)], false));
        }
    }
    let options = if (suffix.starts_with('(') && suffix.ends_with(')'))
        || (suffix.starts_with('[') && suffix.ends_with(']'))
    {
        &suffix[1..suffix.len() - 1]
    } else {
        suffix
    };
    let (modifiers, pin) = parse_short_message_modifiers(options)?;
    Some((reply, modifiers, pin))
}

fn parse_short_message_modifiers(value: &str) -> Option<(Vec<(String, String)>, bool)> {
    let values = split_api_arguments(value)?;
    if values.is_empty() {
        return None;
    }
    let mut modifiers = Vec::with_capacity(values.len());
    let mut pin = false;
    for value in values {
        if value.trim().eq_ignore_ascii_case("pin") {
            if pin {
                return None;
            }
            pin = true;
            continue;
        }
        let (parameter, normalized) = compact_modifier("sendMessage", value.trim())?;
        if modifiers.iter().any(|(name, _)| name == parameter) {
            return None;
        }
        modifiers.push((parameter.to_owned(), normalized));
    }
    Some((modifiers, pin))
}

fn parse_short_inline_keyboard(value: &str) -> Option<String> {
    let entries = value.strip_prefix('[')?.strip_suffix(']')?.trim();
    let buttons = split_api_arguments(entries)?;
    if buttons.is_empty() {
        return None;
    }
    let mut serialized = Vec::with_capacity(buttons.len());
    for button in buttons {
        let colon = find_unquoted(&button, ':')?;
        let label = parse_short_button_component(&button[..colon])?;
        let callback = parse_short_button_component(&button[colon + 1..])?;
        serialized.push(format!(
            "{{\"text\":{},\"callback_data\":{}}}",
            json_quote(&label),
            json_quote(&callback)
        ));
    }
    Some(format!(
        "{{\"inline_keyboard\":[[{}]]}}",
        serialized.join(",")
    ))
}

fn parse_short_button_component(value: &str) -> Option<String> {
    let value = value.trim();
    if let Some(quoted) = parse_quoted_value(value) {
        return Some(quoted);
    }
    (!value.is_empty() && !value.chars().any(char::is_whitespace)).then(|| value.to_owned())
}

fn json_quote(value: &str) -> String {
    let mut output = String::from("\"");
    for ch in value.chars() {
        match ch {
            '"' => output.push_str("\\\""),
            '\\' => output.push_str("\\\\"),
            '\n' => output.push_str("\\n"),
            '\r' => output.push_str("\\r"),
            '\t' => output.push_str("\\t"),
            '\u{08}' => output.push_str("\\b"),
            '\u{0c}' => output.push_str("\\f"),
            ch if ch <= '\u{1f}' => output.push_str(&format!("\\u{:04x}", ch as u32)),
            ch => output.push(ch),
        }
    }
    output.push('"');
    output
}

fn parse_dependencies(value: &str) -> Option<Vec<String>> {
    let rest = value.strip_prefix("requires")?.trim();
    if rest.is_empty() {
        return None;
    }
    let mut dependencies = Vec::new();
    for dependency in rest.split(',') {
        let dependency = dependency.trim();
        if dependency.is_empty()
            || dependency.contains('"')
            || dependencies.iter().any(|item| item == dependency)
        {
            return None;
        }
        dependencies.push(dependency.to_owned());
    }
    Some(dependencies)
}

fn parse_block_reference(value: &str) -> Option<(String, String)> {
    let value = value.trim();
    let (language, name) = value.split_once(':').unwrap_or((value, "default"));
    if !matches!(
        language,
        "go" | "lua" | "rs" | "rb" | "py" | "cpp" | "js" | "ts"
    ) {
        return None;
    }
    if name.is_empty() || name.chars().any(char::is_whitespace) {
        return None;
    }
    Some((language.to_owned(), name.to_owned()))
}

fn parse_compact_action_route(value: &str) -> Option<(String, Target, String)> {
    let split = value
        .char_indices()
        .find(|(_, character)| character.is_whitespace())
        .map(|(index, _)| index);
    let (pattern, action) = match split {
        Some(index) => (
            normalize_pattern(value[..index].trim()),
            value[index..].trim(),
        ),
        None => (normalize_pattern(value.trim()), ""),
    };
    if pattern.is_empty() {
        return None;
    }
    if is_redundant_shortcut_api(&pattern, action)
        || is_api_shorthand(action)
        || has_named_api_arguments(action)
    {
        return None;
    }
    if let Some(target) = parse_shortest_route_target(&pattern, action) {
        return Some((pattern, target, String::new()));
    }
    if action.is_empty() || action.starts_with('"') {
        return None;
    }
    if let Some((language, name)) = parse_block_reference(action) {
        return Some((pattern, Target::Block { language, name }, String::new()));
    }
    None
}

fn parse_shortest_route_target(pattern: &str, action: &str) -> Option<Target> {
    if pattern == "callback_query" || pattern.starts_with("callback_query:") {
        if let Some((reply, suffix)) = parse_quoted_prefix(action) {
            let suffix = suffix.trim();
            let alert = if suffix.is_empty() {
                false
            } else if suffix.eq_ignore_ascii_case("alert") {
                true
            } else {
                return None;
            };
            let alert_parameter = if alert { " show_alert=true" } else { "" };
            return parse_api_action(&format!(
                "answerCallbackQuery(callback_query_id=\"{{callback_query_id}}\" text={reply}{alert_parameter})"
            ))
            .map(|(method, params)| Target::Api { method, params });
        }
    }
    if pattern == "inline_query" || pattern.starts_with("inline_query:") {
        let results = action.trim();
        if results.starts_with('[') && results.ends_with(']') {
            return parse_api_action(&format!(
                "answerInlineQuery(inline_query_id=\"{{inline_query_id}}\" results={results})"
            ))
            .map(|(method, params)| Target::Api { method, params });
        }
    }

    if action.contains('|') {
        let parts = split_shortest_sequence(action)?;
        if parts.len() < 2 {
            return None;
        }
        let mut actions = Vec::with_capacity(parts.len());
        for (index, part) in parts.iter().enumerate() {
            if index == 0 {
                actions.push(parse_api_action(&format!("sendMessage({part})"))?);
            } else {
                actions.push(parse_typed_media_action(part)?);
            }
        }
        return Some(Target::Batch(actions));
    }

    let command = pattern.strip_prefix('/')?;
    if command == "send" {
        if let Some((text, options, pin)) = parse_reply_suffix(action) {
            let mut params = vec![("text".into(), text)];
            params.extend(options);
            if pin {
                let mut pin_params = vec![("message_id".into(), "{last_message_id}".into())];
                if let Some((_, notification)) = params
                    .iter()
                    .find(|(name, _)| name == "disable_notification")
                {
                    pin_params.push(("disable_notification".into(), notification.clone()));
                }
                return Some(Target::Batch(vec![
                    ("sendMessage".into(), params),
                    ("pinChatMessage".into(), pin_params),
                ]));
            }
            return Some(Target::Api {
                method: "sendMessage".into(),
                params,
            });
        }
    }
    let method = match command {
        "photo" => "sendPhoto",
        "document" => "sendDocument",
        "location" => "sendLocation",
        "edit" => "editMessageText",
        "poll" => "sendPoll",
        "reply" => {
            let (method, mut params) = parse_api_action(&format!("sendMessage({action})"))?;
            params.push((
                "reply_parameters".into(),
                "{\"message_id\":{message_id}}".into(),
            ));
            return Some(Target::Api { method, params });
        }
        "forward" if action.is_empty() => {
            return parse_api_action(
                "forwardMessage(from_chat_id={chat_id} message_id={message_id})",
            )
            .map(|(method, params)| Target::Api { method, params });
        }
        "copy" if action.is_empty() => {
            return parse_api_action("copyMessage(from_chat_id={chat_id} message_id={message_id})")
                .map(|(method, params)| Target::Api { method, params });
        }
        "album" => "sendMediaGroup",
        "webhook" => "setWebhook",
        "off" if action.is_empty() => "deleteWebhook",
        "send" | "post" => "sendMessage",
        "ban" => "banChatMember",
        "count" => "getChatMemberCount",
        _ => api_method_for_route(command)?,
    };
    let (method, mut params) = parse_api_action(&format!("{method}({action})"))?;
    if command == "post" {
        params.push(("chat_id".into(), "{configured_channel_id}".into()));
    }
    Some(Target::Api { method, params })
}

const PREFERRED_API_ROUTES: &[(&str, &str)] = &[
    ("sendMessage", "send"),
    ("sendPhoto", "photo"),
    ("sendDocument", "document"),
    ("sendLocation", "location"),
    ("sendPoll", "poll"),
    ("editMessageText", "edit"),
    ("sendMediaGroup", "album"),
    ("forwardMessage", "forward"),
    ("copyMessage", "copy"),
    ("getUpdates", "updates"),
    ("setWebhook", "webhook"),
    ("deleteWebhook", "off"),
    ("banChatMember", "ban"),
    ("getChatMemberCount", "count"),
];

fn api_method_for_route(route: &str) -> Option<&'static str> {
    api_route_aliases()
        .into_iter()
        .find_map(|(alias, method)| (alias == route).then_some(method))
}

fn api_route_aliases() -> Vec<(String, &'static str)> {
    let candidates: Vec<(&str, String, bool, String)> = api_schema::API_METHODS
        .iter()
        .filter(|method| !matches!(**method, "answerCallbackQuery" | "answerInlineQuery"))
        .map(|method| {
            let preferred = PREFERRED_API_ROUTES
                .iter()
                .find_map(|(candidate_method, route)| {
                    (*candidate_method == *method).then_some(*route)
                });
            let full = kebab_case_api_method(method);
            let candidate = preferred
                .map(str::to_owned)
                .unwrap_or_else(|| shortened_api_method_route(method, &full));
            (*method, candidate, preferred.is_some(), full)
        })
        .collect();
    let mut counts = HashMap::new();
    for (_, candidate, _, _) in &candidates {
        *counts.entry(candidate.clone()).or_insert(0usize) += 1;
    }
    candidates
        .into_iter()
        .map(|(method, candidate, preferred, full)| {
            let alias = if preferred || counts[&candidate] == 1 {
                candidate
            } else {
                full
            };
            (alias, method)
        })
        .collect()
}

fn kebab_case_api_method(method: &str) -> String {
    let mut route = String::with_capacity(method.len() + 8);
    let mut previous_was_lower_or_digit = false;
    for character in method.chars() {
        if character.is_ascii_uppercase() && previous_was_lower_or_digit {
            route.push('-');
        }
        route.push(character.to_ascii_lowercase());
        previous_was_lower_or_digit = character.is_ascii_lowercase() || character.is_ascii_digit();
    }
    route
}

fn shortened_api_method_route(method: &str, full: &str) -> String {
    const ACTION_PREFIXES: &[&str] = &[
        "add", "answer", "approve", "ban", "close", "convert", "copy", "create", "decline",
        "delete", "edit", "export", "forward", "get", "gift", "hide", "leave", "log", "open",
        "pin", "post", "promote", "read", "refund", "remove", "reopen", "replace", "repost",
        "restrict", "revoke", "save", "send", "set", "stop", "transfer", "unban", "unhide",
        "unpin", "upgrade", "upload", "verify",
    ];
    let Some((prefix, suffix)) = full.split_once('-') else {
        return full.to_owned();
    };
    if ACTION_PREFIXES.contains(&prefix) && !suffix.is_empty() {
        let original_prefix = method
            .chars()
            .take_while(|character| character.is_ascii_lowercase())
            .collect::<String>();
        if !original_prefix.is_empty() {
            return suffix.to_owned();
        }
    }
    full.to_owned()
}

fn is_redundant_shortcut_api(pattern: &str, action: &str) -> bool {
    if action.contains(';') {
        if let Some(parts) = split_api_sequence(action) {
            if parts.len() > 1 {
                let Some(actions) = parts
                    .iter()
                    .map(|part| parse_api_action(part))
                    .collect::<Option<Vec<_>>>()
                else {
                    return false;
                };
                return actions[0].0 == "sendMessage"
                    && actions[1..].iter().all(|(method, _)| {
                        matches!(
                            method.as_str(),
                            "sendPhoto" | "sendVideo" | "sendAudio" | "sendDocument"
                        )
                    });
            }
        }
    }

    if !is_api_shorthand(action) {
        return false;
    }
    let Some(open) = action.find('(') else {
        return false;
    };
    let requested_method = action[..open].trim();
    if matches!(
        requested_method,
        "reply"
            | "replyMessage"
            | "forward"
            | "copy"
            | "poll"
            | "webhook"
            | "unwebhook"
            | "send_message"
    ) {
        return true;
    }
    let method = normalize_api_method(requested_method);
    let command = pattern.strip_prefix('/').unwrap_or("");
    let methods: &[&str] = match command {
        "photo" => &["sendPhoto"],
        "document" => &["sendDocument"],
        "location" => &["sendLocation"],
        "edit" => &["editMessageText"],
        "poll" => &["poll", "getUpdates", "sendPoll"],
        "reply" => &["reply", "replyMessage", "sendMessage"],
        "forward" => &["forward", "forwardMessage"],
        "copy" => &["copy", "copyMessage"],
        "album" => &["sendMediaGroup"],
        "webhook" => &["webhook", "setWebhook"],
        "off" => &["unwebhook", "deleteWebhook"],
        "send" | "post" => &["send_message", "sendMessage"],
        "ban" => &["kickChatMember", "banChatMember"],
        "count" => &["getChatMembersCount", "getChatMemberCount"],
        _ if pattern == "callback_query" || pattern.starts_with("callback_query:") => {
            &["answerCallbackQuery"]
        }
        _ if pattern == "inline_query" || pattern.starts_with("inline_query:") => {
            &["answerInlineQuery"]
        }
        _ => &[],
    };
    if methods.contains(&requested_method) || methods.contains(&method.as_str()) {
        return true;
    }

    if let Some(command) = pattern.strip_prefix('/') {
        if api_method_for_route(command) == Some(method.as_str()) {
            return true;
        }
    }

    if method == "sendMessage" {
        if let Some((_, params)) = parse_api_action(action) {
            return params.iter().any(|(name, _)| name == "text")
                && params.iter().all(|(name, value)| match name.as_str() {
                    "text" => true,
                    "parse_mode" => matches!(
                        value.to_ascii_lowercase().as_str(),
                        "html" | "markdown" | "markdownv2"
                    ),
                    "disable_notification" => matches!(value.as_str(), "true" | "false"),
                    _ => false,
                });
        }
    }
    false
}

fn parse_quoted_prefix(value: &str) -> Option<(String, &str)> {
    let value = value.trim_start();
    if !value.starts_with('"') {
        return None;
    }
    let mut escaped = false;
    for (index, ch) in value.char_indices().skip(1) {
        if escaped {
            escaped = false;
        } else if ch == '\\' {
            escaped = true;
        } else if ch == '"' {
            let quoted = parse_quoted_value(&value[..=index])?;
            return Some((json_quote(&quoted), &value[index + 1..]));
        }
    }
    None
}

fn split_shortest_sequence(value: &str) -> Option<Vec<String>> {
    let mut parts = Vec::new();
    let mut quoted = false;
    let mut escaped = false;
    let mut nesting = 0i32;
    let mut start = 0;
    for (index, ch) in value.char_indices() {
        if escaped {
            escaped = false;
            continue;
        }
        if quoted {
            match ch {
                '\\' => escaped = true,
                '"' => quoted = false,
                _ => {}
            }
            continue;
        }
        match ch {
            '"' => quoted = true,
            '(' | '[' | '{' => nesting += 1,
            ')' | ']' | '}' => nesting -= 1,
            '|' if nesting == 0 => {
                let part = value[start..index].trim();
                if part.is_empty() {
                    return None;
                }
                parts.push(part.to_owned());
                start = index + ch.len_utf8();
            }
            _ => {}
        }
        if nesting < 0 {
            return None;
        }
    }
    if quoted || nesting != 0 {
        return None;
    }
    let last = value[start..].trim();
    if last.is_empty() {
        return None;
    }
    parts.push(last.to_owned());
    Some(parts)
}

fn parse_typed_media_action(value: &str) -> Option<(String, Vec<(String, String)>)> {
    let arguments = split_api_arguments(value)?;
    let (kind, media) = arguments.first()?.split_once(':')?;
    let method = match kind.trim() {
        "photo" => "sendPhoto",
        "video" => "sendVideo",
        "audio" => "sendAudio",
        "document" => "sendDocument",
        _ => return None,
    };
    let media = media.trim();
    let mut values = if let Some(caption) = arguments.get(1) {
        vec![caption.clone(), media.to_owned()]
    } else {
        vec![media.to_owned()]
    };
    values.extend(arguments.iter().skip(2).cloned());
    parse_api_action(&format!("{method}({})", values.join(", ")))
}

fn split_api_sequence(value: &str) -> Option<Vec<String>> {
    let mut parts = Vec::new();
    let mut quoted = false;
    let mut escaped = false;
    let mut nesting = 0i32;
    let mut start = 0;
    for (index, ch) in value.char_indices() {
        if escaped {
            escaped = false;
            continue;
        }
        if quoted {
            match ch {
                '\\' => escaped = true,
                '"' => quoted = false,
                _ => {}
            }
            continue;
        }
        match ch {
            '"' => quoted = true,
            '(' | '[' | '{' => nesting += 1,
            ')' | ']' | '}' => nesting -= 1,
            ';' if nesting == 0 => {
                let part = value[start..index].trim();
                if part.is_empty() {
                    return None;
                }
                parts.push(part.to_owned());
                start = index + ch.len_utf8();
            }
            _ => {}
        }
        if nesting < 0 {
            return None;
        }
    }
    if quoted || nesting != 0 {
        return None;
    }
    let last = value[start..].trim();
    if last.is_empty() {
        return None;
    }
    parts.push(last.to_owned());
    Some(parts)
}

fn collect_statement(lines: &[&str], start: usize) -> (String, usize) {
    let mut result = String::new();
    let mut quoted = false;
    let mut escaped = false;
    let mut nesting = 0i32;
    for (index, line) in lines.iter().enumerate().skip(start) {
        if !result.is_empty() {
            result.push('\n');
        }
        result.push_str(line);
        for ch in line.chars() {
            if escaped {
                escaped = false;
                continue;
            }
            match ch {
                '\\' if quoted => escaped = true,
                '"' => quoted = !quoted,
                '(' | '[' | '{' if !quoted => nesting += 1,
                ')' | ']' | '}' if !quoted => nesting -= 1,
                _ => {}
            }
        }
        if !quoted && nesting <= 0 {
            return (result, index + 1);
        }
    }
    (result, lines.len())
}

fn collect_block(lines: &[&str], start: usize, open: usize) -> (String, usize, bool) {
    let mut source = String::new();
    let mut depth = 1i32;
    let mut quote = None;
    let mut escaped = false;
    let mut block_comment = false;
    let mut first = true;
    for (index, line) in lines.iter().enumerate().skip(start) {
        let content = if first { &line[open + 1..] } else { *line };
        first = false;
        let mut close_at = None;
        let mut line_comment = false;
        let mut chars = content.char_indices().peekable();
        while let Some((offset, ch)) = chars.next() {
            if line_comment {
                break;
            }
            if block_comment {
                if ch == '*' && chars.peek().map(|(_, next)| *next) == Some('/') {
                    chars.next();
                    block_comment = false;
                }
                continue;
            }
            if let Some(current_quote) = quote {
                if escaped {
                    escaped = false;
                    continue;
                }
                if ch == '\\' {
                    escaped = true;
                } else if ch == current_quote {
                    quote = None;
                }
                continue;
            }
            if ch == '/' {
                match chars.peek().map(|(_, next)| *next) {
                    Some('/') => {
                        chars.next();
                        line_comment = true;
                        continue;
                    }
                    Some('*') => {
                        chars.next();
                        block_comment = true;
                        continue;
                    }
                    _ => {}
                }
            }
            if matches!(ch, '"' | '\'' | '`') {
                quote = Some(ch);
                continue;
            }
            if escaped {
                escaped = false;
                continue;
            }
            match ch {
                '{' => depth += 1,
                '}' => {
                    depth -= 1;
                    if depth == 0 {
                        close_at = Some(offset);
                        break;
                    }
                }
                _ => {}
            }
        }
        let before_close = close_at.map_or(content, |offset| &content[..offset]);
        if !before_close.is_empty() {
            if !source.is_empty() {
                source.push('\n');
            }
            source.push_str(before_close);
        }
        if let Some(close_offset) = close_at {
            let trailing = &content[close_offset + 1..].trim();
            if !trailing.is_empty() && !trailing.starts_with("//") && !trailing.starts_with('#') {
                return (source, index + 1, false);
            }
            return (source, index + 1, true);
        }
    }
    (source, lines.len(), false)
}

fn parse_api_action(value: &str) -> Option<(String, Vec<(String, String)>)> {
    let trimmed = value.trim();
    let open = trimmed.find('(')?;
    if !trimmed.ends_with(')') {
        return None;
    }
    let requested_method = trimmed[..open].trim();
    let method = normalize_api_method(requested_method);
    if method.is_empty()
        || !method
            .chars()
            .all(|ch| ch.is_ascii_alphanumeric() || ch == '_')
    {
        return None;
    }
    let arguments = split_api_arguments(&trimmed[open + 1..trimmed.len() - 1])?;
    let mut positional = Vec::new();
    let mut params = Vec::new();
    for argument in arguments {
        let named_equal = find_unquoted(&argument, '=').filter(|equal| {
            let name = argument[..*equal].trim();
            !name.is_empty()
                && name
                    .chars()
                    .all(|ch| ch.is_ascii_alphanumeric() || ch == '_')
        });
        if let Some(equal) = named_equal {
            let name = argument[..equal].trim();
            params.push((name.to_owned(), parse_api_value(&argument[equal + 1..])?));
        } else {
            let value = parse_api_value(&argument)?;
            positional.push((value, argument.trim().starts_with('"')));
        }
    }

    let positional_names = positional_api_parameters(&method);
    if positional.len() > positional_names.len() {
        return None;
    }
    params.extend(assign_positional_api_parameters(
        &method,
        &positional,
        &positional_names,
    )?);
    Some((method, params))
}

/// Split at commas or whitespace outside strings and nested API/JSON values.
/// This accepts both `method("text", id, 7)` and the compact
/// `method("text" id, 7)` spelling without breaking JSON arrays/objects.
fn split_api_arguments(args: &str) -> Option<Vec<String>> {
    let mut arguments = Vec::new();
    let mut current = String::new();
    let mut quoted = false;
    let mut escaped = false;
    let mut nesting = Vec::new();
    let mut after_comma = false;
    let mut chars = args.chars().peekable();
    while let Some(ch) = chars.next() {
        if escaped {
            current.push(ch);
            escaped = false;
            continue;
        }
        if quoted {
            current.push(ch);
            match ch {
                '\\' => escaped = true,
                '"' => quoted = false,
                _ => {}
            }
            continue;
        }
        match ch {
            '"' => {
                quoted = true;
                current.push(ch);
            }
            '(' | '[' | '{' => {
                nesting.push(ch);
                current.push(ch);
            }
            ')' | ']' | '}' => {
                let expected = match ch {
                    ')' => '(',
                    ']' => '[',
                    _ => '{',
                };
                if nesting.pop() != Some(expected) {
                    return None;
                }
                current.push(ch);
            }
            ',' if nesting.is_empty() => {
                if current.trim().is_empty() {
                    if arguments.is_empty() || after_comma {
                        return None;
                    }
                } else {
                    arguments.push(current.trim().to_owned());
                    current.clear();
                }
                after_comma = true;
            }
            ch if ch.is_whitespace() && nesting.is_empty() => {
                let around_equals = current.trim_end().ends_with('=')
                    || chars.clone().find(|next| !next.is_whitespace()) == Some('=');
                if around_equals {
                    current.push(ch);
                } else if !current.trim().is_empty() {
                    arguments.push(current.trim().to_owned());
                    current.clear();
                }
            }
            _ => {
                current.push(ch);
                after_comma = false;
            }
        }
    }
    if quoted || escaped || !nesting.is_empty() {
        return None;
    }
    if !current.trim().is_empty() {
        arguments.push(current.trim().to_owned());
        after_comma = false;
    }
    if after_comma {
        return None;
    }
    Some(arguments)
}

fn positional_api_parameters(method: &str) -> Vec<&'static str> {
    let mut preferred: Vec<&'static str> = match method {
        "sendMessage" => vec!["text", "parse_mode", "disable_notification"],
        "sendPhoto" => vec!["photo", "caption"],
        "sendDocument" => vec!["document", "caption"],
        "sendAudio" => vec!["audio", "caption"],
        "sendVideo" => vec!["video", "caption"],
        "sendAnimation" => vec!["animation", "caption"],
        "sendVoice" => vec!["voice", "caption"],
        "sendPoll" => vec!["question", "options"],
        "sendLocation" | "editMessageLiveLocation" => vec!["latitude", "longitude"],
        "editMessageText" => vec!["text", "chat_id", "message_id"],
        "editMessageCaption" => vec!["caption", "chat_id", "message_id"],
        "editMessageReplyMarkup" => vec!["chat_id", "message_id", "reply_markup"],
        _ => Vec::new(),
    };
    let required: Vec<&str> = api_schema::API_REQUIRED_PARAMETERS
        .iter()
        .filter_map(|(name, parameter)| (*name == method).then_some(*parameter))
        .collect();
    for parameter in required.iter().copied().filter(|name| *name != "chat_id") {
        if !preferred.contains(&parameter) {
            preferred.push(parameter);
        }
    }
    if preferred.is_empty() && required.contains(&"chat_id") {
        preferred.push("chat_id");
    }
    let optional: Vec<&'static str> = api_schema::API_PARAMETERS
        .iter()
        .filter_map(|(name, parameter)| {
            (*name == method && *parameter != "chat_id" && !preferred.contains(parameter))
                .then_some(*parameter)
        })
        .collect();
    preferred.extend(optional);
    preferred
}

fn assign_positional_api_parameters(
    method: &str,
    arguments: &[(String, bool)],
    parameter_names: &[&str],
) -> Option<Vec<(String, String)>> {
    if arguments.is_empty() {
        return Some(Vec::new());
    }
    let mut assigned = Vec::new();
    let mut used = Vec::new();
    if method == "editMessageText" && arguments.len() >= 3 {
        let text = &arguments[0];
        let (first, second) = (&arguments[1].0, &arguments[2].0);
        let (chat_id, message_id) =
            if first == "{chat_id}" || first.starts_with('-') || first.starts_with('@') {
                (first, second)
            } else if second == "{chat_id}" || second.starts_with('-') || second.starts_with('@') {
                (second, first)
            } else if first.parse::<i64>().ok()? >= second.parse::<i64>().ok()? {
                (first, second)
            } else {
                (second, first)
            };
        assigned.push(("text".to_owned(), text.0.clone()));
        assigned.push(("chat_id".to_owned(), chat_id.clone()));
        assigned.push(("message_id".to_owned(), message_id.clone()));
        used.extend(["text", "chat_id", "message_id"]);
    }
    if method == "editMessageText" && arguments.len() == 2 {
        let target = &arguments[1].0;
        if target.parse::<i64>().is_err()
            && !target.starts_with('-')
            && !target.starts_with('@')
            && target != "{chat_id}"
        {
            assigned.push(("text".to_owned(), arguments[0].0.clone()));
            assigned.push(("inline_message_id".to_owned(), target.clone()));
            used.extend(["text", "inline_message_id"]);
        }
    }

    let media_parameter = match method {
        "sendPhoto" => Some("photo"),
        "sendDocument" => Some("document"),
        "sendAudio" => Some("audio"),
        "sendVideo" => Some("video"),
        "sendAnimation" => Some("animation"),
        "sendVoice" => Some("voice"),
        _ => None,
    };
    if let Some(media_parameter) = media_parameter {
        if arguments.len() >= 2 {
            let first_is_media = looks_like_media_reference(&arguments[0].0);
            let second_is_media = looks_like_media_reference(&arguments[1].0);
            if first_is_media && !second_is_media {
                return None;
            }
            let media_value = normalize_media_value(method, media_parameter, &arguments[1].0);
            assigned.push((media_parameter.to_owned(), media_value));
            assigned.push(("caption".to_owned(), arguments[0].0.clone()));
            used.extend([media_parameter, "caption"]);
        }
    }

    if method == "sendMessage" {
        assigned.push(("text".to_owned(), arguments[0].0.clone()));
        used.push("text");
        for (value, _) in arguments.iter().skip(1) {
            let lower = value.to_ascii_lowercase();
            let (parameter, normalized) = match lower.as_str() {
                "html" => ("parse_mode", "HTML".to_owned()),
                "markdown" => ("parse_mode", "Markdown".to_owned()),
                "markdownv2" => ("parse_mode", "MarkdownV2".to_owned()),
                "mute" | "silent" | "quiet" | "true" => ("disable_notification", "true".to_owned()),
                "unmute" | "notify" | "false" => ("disable_notification", "false".to_owned()),
                _ if value.trim_start().starts_with('{') => ("reply_markup", value.clone()),
                _ if value.trim_start().starts_with('[') => ("entities", value.clone()),
                _ => ("", String::new()),
            };
            if !parameter.is_empty() && !used.contains(&parameter) {
                assigned.push((parameter.to_owned(), normalized));
                used.push(parameter);
            } else if parameter.is_empty() {
                let next = parameter_names
                    .iter()
                    .copied()
                    .find(|name| !used.contains(name))?;
                assigned.push((next.to_owned(), value.clone()));
                used.push(next);
            }
        }
    }

    if method != "sendMessage" {
        let primary_count = positional_primary_count(method);
        for (value, _) in arguments.iter().skip(primary_count) {
            if let Some((parameter, normalized)) = compact_modifier(method, value) {
                if !used.contains(&parameter) {
                    assigned.push((parameter.to_owned(), normalized));
                    used.push(parameter);
                }
            }
        }
    }

    for (index, (value, _)) in arguments.iter().enumerate() {
        if assigned.len() == arguments.len() {
            break;
        }
        if method == "sendMessage" && index == 0 {
            continue;
        }
        if method == "editMessageText" && index < 3 {
            continue;
        }
        if method != "sendMessage"
            && index >= positional_primary_count(method)
            && compact_modifier(method, value).is_some()
        {
            continue;
        }
        if method.starts_with("send")
            && matches!(
                method,
                "sendPhoto"
                    | "sendDocument"
                    | "sendAudio"
                    | "sendVideo"
                    | "sendAnimation"
                    | "sendVoice"
            )
            && index < 2
            && !used.is_empty()
        {
            continue;
        }
        let name = parameter_names
            .iter()
            .copied()
            .find(|name| !used.contains(name))?;
        let value = normalize_positional_api_value(method, name, value);
        assigned.push((name.to_owned(), value));
        used.push(name);
    }
    Some(assigned)
}

fn media_parameter_for(method: &str) -> Option<&'static str> {
    match method {
        "sendPhoto" => Some("photo"),
        "sendDocument" => Some("document"),
        "sendAudio" => Some("audio"),
        "sendVideo" => Some("video"),
        "sendAnimation" => Some("animation"),
        "sendVoice" => Some("voice"),
        _ => None,
    }
}

fn normalize_media_value(method: &str, parameter: &str, value: &str) -> String {
    if media_parameter_for(method) == Some(parameter) && is_local_media_path(value) {
        format!(
            "file(\"{}\")",
            value.replace('\\', "\\\\").replace('"', "\\\"")
        )
    } else {
        value.to_owned()
    }
}

fn looks_like_media_reference(value: &str) -> bool {
    let lower = value.to_ascii_lowercase();
    lower.starts_with("http://")
        || lower.starts_with("https://")
        || lower.starts_with("file_id:")
        || lower.starts_with("attach://")
        || is_local_media_path(value)
}

fn normalize_positional_api_value(method: &str, parameter: &str, value: &str) -> String {
    let value = normalize_media_value(method, parameter, value);
    if method == "sendMediaGroup" && parameter == "media" {
        if let Some(media) = compact_media_group(&value) {
            return media;
        }
    }
    if method == "sendPoll" && parameter == "options" {
        if let Some(options) = compact_poll_options(&value) {
            return options;
        }
    }
    value
}

fn compact_media_group(value: &str) -> Option<String> {
    let inner = value.strip_prefix('[')?.strip_suffix(']')?.trim();
    let items = split_api_arguments(inner)?;
    if items.is_empty() {
        return None;
    }
    let mut result = Vec::with_capacity(items.len());
    for item in items {
        let (kind, media) = item.split_once(':')?;
        let kind = kind.trim();
        if !matches!(kind, "photo" | "video" | "audio" | "document") {
            return None;
        }
        let media = media.trim();
        if media.is_empty() || media.starts_with('{') || media.starts_with('[') {
            return None;
        }
        let media = parse_quoted_value(media).unwrap_or_else(|| media.to_owned());
        result.push(format!(
            "{{\"type\":{},\"media\":{}}}",
            json_quote(kind),
            json_quote(&media)
        ));
    }
    Some(format!("[{}]", result.join(",")))
}

fn compact_poll_options(value: &str) -> Option<String> {
    let inner = value.strip_prefix('[')?.strip_suffix(']')?.trim();
    let values = split_api_arguments(inner)?;
    let mut options = Vec::with_capacity(values.len());
    for item in values {
        if item.starts_with('{') || item.starts_with('[') {
            return None;
        }
        let option = parse_quoted_value(&item).unwrap_or_else(|| item.trim().to_owned());
        if option.is_empty() || option.chars().any(char::is_whitespace) && !item.starts_with('"') {
            return None;
        }
        options.push(json_quote(&option));
    }
    Some(format!("[{}]", options.join(",")))
}

fn is_local_media_path(value: &str) -> bool {
    !value.contains("://")
        && (value.starts_with("./")
            || value.starts_with("../")
            || value.starts_with('/')
            || value.contains('/'))
}

fn positional_primary_count(method: &str) -> usize {
    match method {
        "sendMessage" => 1,
        "sendPhoto"
        | "sendDocument"
        | "sendAudio"
        | "sendVideo"
        | "sendAnimation"
        | "sendVoice"
        | "sendPoll"
        | "sendLocation"
        | "editMessageLiveLocation" => 2,
        "editMessageText" | "editMessageCaption" | "editMessageReplyMarkup" => 3,
        _ => api_schema::API_REQUIRED_PARAMETERS
            .iter()
            .filter(|(name, parameter)| *name == method && *parameter != "chat_id")
            .count(),
    }
}

fn compact_modifier(method: &str, value: &str) -> Option<(&'static str, String)> {
    let lower = value.to_ascii_lowercase();
    let (parameter, normalized) = match lower.as_str() {
        "html" => {
            let parameter = if api_schema::API_PARAMETERS.contains(&(method, "parse_mode")) {
                "parse_mode"
            } else if api_schema::API_PARAMETERS.contains(&(method, "question_parse_mode")) {
                "question_parse_mode"
            } else {
                return None;
            };
            (parameter, "HTML".to_owned())
        }
        "markdown" => {
            let parameter = if api_schema::API_PARAMETERS.contains(&(method, "parse_mode")) {
                "parse_mode"
            } else if api_schema::API_PARAMETERS.contains(&(method, "question_parse_mode")) {
                "question_parse_mode"
            } else {
                return None;
            };
            (parameter, "Markdown".to_owned())
        }
        "markdownv2" => {
            let parameter = if api_schema::API_PARAMETERS.contains(&(method, "parse_mode")) {
                "parse_mode"
            } else if api_schema::API_PARAMETERS.contains(&(method, "question_parse_mode")) {
                "question_parse_mode"
            } else {
                return None;
            };
            (parameter, "MarkdownV2".to_owned())
        }
        "mute" | "silent" | "quiet" => ("disable_notification", "true".to_owned()),
        "unmute" | "notify" => ("disable_notification", "false".to_owned()),
        _ => return None,
    };
    api_schema::API_PARAMETERS
        .contains(&(method, parameter))
        .then_some((parameter, normalized))
}

fn parse_api_value(value: &str) -> Option<String> {
    let value = value.trim();
    if value.starts_with("json(") && value.ends_with(')') {
        let json = value[5..value.len() - 1].trim();
        return (!json.is_empty()).then(|| json.to_owned());
    }
    if value.starts_with("file(") && value.ends_with(')') {
        let path = parse_quoted_value(&value[5..value.len() - 1])?;
        return Some(format!("file(\"{}\")", path.replace('"', "\\\"")));
    }
    if let Some(quoted) = parse_quoted_value(value) {
        return Some(quoted);
    }
    if (value.starts_with('[') && value.ends_with(']'))
        || (value.starts_with('{') && value.ends_with('}'))
    {
        return Some(value.to_owned());
    }
    if matches!(value, "true" | "false")
        || value.parse::<i64>().is_ok()
        || value.parse::<f64>().is_ok()
    {
        return Some(value.to_owned());
    }
    (!value.is_empty() && !value.chars().any(char::is_whitespace)).then(|| value.to_owned())
}

fn normalize_api_method(method: &str) -> String {
    compat::method(method).to_owned()
}

fn is_api_shorthand(value: &str) -> bool {
    let trimmed = value.trim();
    let Some(open) = trimmed.find('(') else {
        return false;
    };
    trimmed.ends_with(')')
        && !trimmed[..open].is_empty()
        && trimmed[..open]
            .chars()
            .all(|ch| ch.is_ascii_alphanumeric() || ch == '_')
        && trimmed[..open]
            .chars()
            .next()
            .is_some_and(|ch| ch.is_ascii_alphabetic())
}

fn has_named_api_arguments(value: &str) -> bool {
    let Some(arguments) = split_api_arguments(value) else {
        return false;
    };
    arguments.iter().any(|argument| {
        find_unquoted(argument, '=').is_some_and(|equal| {
            let name = argument[..equal].trim();
            !name.is_empty()
                && name
                    .chars()
                    .all(|character| character.is_ascii_alphanumeric() || character == '_')
        })
    })
}

fn normalize_pattern(value: &str) -> String {
    value.trim().to_owned()
}

fn is_valid_route_pattern(value: &str) -> bool {
    let parts: Vec<&str> = value.split_whitespace().collect();
    if parts.is_empty() {
        return false;
    }
    if parts.len() == 1 {
        return true;
    }
    if !parts[0].starts_with('/') {
        return false;
    }
    parts[1..].iter().all(|part| {
        part.starts_with('{')
            && part.ends_with('}')
            && part.len() > 2
            && part[1..part.len() - 1]
                .chars()
                .all(|character| character.is_ascii_alphanumeric() || character == '_')
    })
}

fn find_unquoted(value: &str, wanted: char) -> Option<usize> {
    let mut quoted = false;
    let mut escaped = false;
    let mut nested = 0i32;
    for (index, ch) in value.char_indices() {
        if escaped {
            escaped = false;
            continue;
        }
        if ch == wanted && !quoted && nested == 0 {
            return Some(index);
        }
        match ch {
            '\\' if quoted => escaped = true,
            '"' => quoted = !quoted,
            '(' if !quoted => nested += 1,
            ')' if !quoted => nested -= 1,
            _ => {}
        }
    }
    None
}

fn parse_value(value: &str) -> Option<String> {
    if !value.starts_with('"') {
        return Some(value.to_string());
    }
    if !value.ends_with('"') {
        return None;
    }
    let mut result = String::new();
    let mut escaped = false;
    for ch in value[1..value.len() - 1].chars() {
        if escaped {
            result.push(match ch {
                'n' => '\n',
                'r' => '\r',
                't' => '\t',
                '\\' => '\\',
                '"' => '"',
                other => other,
            });
            escaped = false;
        } else if ch == '\\' {
            escaped = true;
        } else if ch == '"' {
            return None;
        } else {
            result.push(ch);
        }
    }
    if escaped {
        return None;
    }
    Some(result)
}

fn parse_quoted_value(value: &str) -> Option<String> {
    let value = value.trim();
    value.starts_with('"').then(|| parse_value(value)).flatten()
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Op {
    Match(String),
    Call {
        language: String,
        name: String,
    },
    Reply(String),
    ApiCall {
        method: String,
        params: Vec<(String, String)>,
    },
    ApiBatch(Vec<(String, Vec<(String, String)>)>),
    ChannelSetup {
        channel: String,
        success: String,
        error: String,
    },
    Halt,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Bytecode {
    pub ops: Vec<Op>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Lir {
    pub blocks: Vec<LirBlock>,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LirBlock {
    pub label: String,
    pub ops: Vec<Op>,
}
pub fn to_lir(bytecode: &Bytecode) -> Lir {
    Lir {
        blocks: vec![LirBlock {
            label: "entry".into(),
            ops: bytecode.ops.clone(),
        }],
    }
}
pub fn validate_bytecode(bytecode: &Bytecode) -> Result<(), Diagnostic> {
    if bytecode.ops.is_empty() {
        return Err(Diagnostic {
            line: 0,
            message: "empty bytecode".into(),
        });
    }
    for (index, op) in bytecode.ops.iter().enumerate() {
        if matches!(op, Op::Match(pattern) if pattern.is_empty()) {
            return Err(Diagnostic {
                line: index,
                message: "empty route match".into(),
            });
        }
    }
    Ok(())
}
#[derive(Debug, Default)]
pub struct Stack {
    values: Vec<String>,
}
impl Stack {
    pub fn push(&mut self, value: impl Into<String>) {
        self.values.push(value.into());
    }
    pub fn pop(&mut self) -> Option<String> {
        self.values.pop()
    }
    pub fn len(&self) -> usize {
        self.values.len()
    }
    pub fn is_empty(&self) -> bool {
        self.values.is_empty()
    }
}
#[derive(Debug, Default)]
pub struct Heap {
    values: HashMap<u64, String>,
    next: u64,
}
impl Heap {
    pub fn alloc(&mut self, value: impl Into<String>) -> u64 {
        self.next += 1;
        self.values.insert(self.next, value.into());
        self.next
    }
    pub fn get(&self, address: u64) -> Option<&str> {
        self.values.get(&address).map(String::as_str)
    }
    pub fn release(&mut self, address: u64) {
        self.values.remove(&address);
    }
}
pub fn compile(program: &Program) -> Result<Bytecode, Vec<Diagnostic>> {
    let mut ops = Vec::new();
    let mut errors = Vec::new();
    for (index, block) in program.blocks.iter().enumerate() {
        if !matches!(
            block.language.as_str(),
            "go" | "lua" | "rs" | "rb" | "py" | "cpp" | "js" | "ts"
        ) {
            errors.push(Diagnostic {
                line: block.line,
                message: format!("unsupported language block: {}", block.language),
            });
        }
        if program.blocks[..index]
            .iter()
            .any(|previous| previous.language == block.language && previous.name == block.name)
        {
            errors.push(Diagnostic {
                line: block.line,
                message: format!(
                    "duplicate block declaration: {}:{}",
                    block.language, block.name
                ),
            });
        }
    }
    for (index, route) in program.routes.iter().enumerate() {
        if program.routes[..index]
            .iter()
            .any(|previous| previous.pattern == route.pattern)
        {
            errors.push(Diagnostic {
                line: route.line,
                message: format!("duplicate route: {}", route.pattern),
            });
        }
    }
    if program.routes.is_empty() {
        if program.blocks.len() != 1 {
            errors.push(Diagnostic {
                line: 0,
                message: "a block-only bot requires exactly one language block; use routes to combine multiple blocks".into(),
            });
        } else {
            // A single language block is a complete catch-all bot handler. The
            // block receives the incoming payload and its stdout becomes the
            // response, while routed .lz programs retain their explicit
            // dispatch behavior below.
            let block = &program.blocks[0];
            ops.push(Op::Match("__lazygram_any__".into()));
            ops.push(Op::Call {
                language: block.language.clone(),
                name: block.name.clone(),
            });
            ops.push(Op::Reply(String::new()));
            ops.push(Op::Halt);
        }
    }
    for r in &program.routes {
        if r.pattern.len() > 128 {
            errors.push(Diagnostic {
                line: 0,
                message: "route pattern too long".into(),
            });
        }
        ops.push(Op::Match(r.pattern.clone()));
        match &r.target {
            Target::Inline(_) => {}
            Target::Block { language, name } => {
                if !program
                    .blocks
                    .iter()
                    .any(|b| &b.language == language && &b.name == name)
                {
                    errors.push(Diagnostic {
                        line: r.line,
                        message: format!("unknown block {language}:{name}"),
                    });
                }
                ops.push(Op::Call {
                    language: language.clone(),
                    name: name.clone(),
                });
            }
            Target::Api { method, params } => {
                validate_api_action(method, params, r.line, &mut errors);
                ops.push(Op::ApiCall {
                    method: method.clone(),
                    params: params.clone(),
                });
            }
            Target::Batch(actions) => {
                for (method, params) in actions {
                    validate_api_action(method, params, r.line, &mut errors);
                }
                ops.push(Op::ApiBatch(actions.clone()));
            }
            Target::ChannelSetup {
                channel,
                success,
                error,
            } => {
                ops.push(Op::ChannelSetup {
                    channel: channel.clone(),
                    success: success.clone(),
                    error: error.clone(),
                });
            }
        }
        if !r.reply.is_empty() || matches!(&r.target, Target::Block { .. }) {
            ops.push(Op::Reply(r.reply.clone()));
        }
        ops.push(Op::Halt);
    }
    if errors.is_empty() {
        let bytecode = Bytecode { ops };
        validate_bytecode(&bytecode).map_err(|error| vec![error])?;
        Ok(bytecode)
    } else {
        Err(errors)
    }
}

fn validate_api_action(
    method: &str,
    params: &[(String, String)],
    line: usize,
    errors: &mut Vec<Diagnostic>,
) {
    if !api_schema::API_METHODS.contains(&method) {
        errors.push(Diagnostic {
            line,
            message: format!("unknown Telegram API method: {method}"),
        });
    }
    let mut seen = HashMap::new();
    for (name, _) in params {
        if !api_schema::API_PARAMETERS.contains(&(method, name.as_str())) {
            errors.push(Diagnostic {
                line,
                message: format!("unknown parameter {name} for API method {method}"),
            });
        }
        if seen.insert(name, true).is_some() {
            errors.push(Diagnostic {
                line,
                message: format!("duplicate API parameter {name} for API method {method}"),
            });
        }
    }
    for (required_method, required_name) in api_schema::API_REQUIRED_PARAMETERS {
        if *required_method == method
            && *required_name != "chat_id"
            && !params.iter().any(|(name, _)| name == required_name)
        {
            errors.push(Diagnostic {
                line,
                message: format!(
                    "missing required parameter {required_name} for API method {method}"
                ),
            });
        }
    }
}

/// Performs structural and capability checks before VM loading.
pub fn compile_with_permissions(
    program: &Program,
    permissions: &PermissionSet,
) -> Result<Bytecode, Vec<Diagnostic>> {
    let mut errors = Vec::new();
    for block in &program.blocks {
        if !matches!(
            block.language.as_str(),
            "go" | "lua" | "rs" | "rb" | "py" | "cpp" | "js" | "ts"
        ) {
            errors.push(Diagnostic {
                line: block.line,
                message: format!("unsupported language block: {}", block.language),
            });
        }
        if !permissions.check(&format!("block.{}.{}", block.language, block.name)) {
            errors.push(Diagnostic {
                line: block.line,
                message: format!("permission denied for {}:{}", block.language, block.name),
            });
        }
    }
    for index in 0..program.routes.len() {
        if program.routes[..index]
            .iter()
            .any(|route| route.pattern == program.routes[index].pattern)
        {
            errors.push(Diagnostic {
                line: program.routes[index].line,
                message: format!("duplicate route: {}", program.routes[index].pattern),
            });
        }
    }
    if errors.is_empty() {
        compile(program)
    } else {
        Err(errors)
    }
}

pub trait Bridge {
    fn call(&mut self, language: &str, name: &str, input: &str) -> Result<String, String>;
}

fn event_parts(input: &str) -> (Option<&str>, &str) {
    let Some(rest) = input.strip_prefix("event:") else {
        return (None, input);
    };
    let Some((kind, payload)) = rest.split_once(':') else {
        return (None, input);
    };
    (Some(kind), payload)
}

fn route_match(pattern: &str, input: &str) -> Option<HashMap<String, String>> {
    let (event_kind, payload) = event_parts(input);
    let route_parts: Vec<&str> = pattern.split_whitespace().collect();
    if route_parts.len() > 1 {
        let input_value = if event_kind == Some("message") {
            payload
        } else {
            input
        };
        let input_parts: Vec<&str> = input_value.split_whitespace().collect();
        if route_parts.len() != input_parts.len() || route_parts[0] != input_parts[0] {
            return None;
        }
        let mut captures = HashMap::new();
        for (route_part, input_part) in route_parts[1..].iter().zip(&input_parts[1..]) {
            if route_part.starts_with('{') && route_part.ends_with('}') {
                captures.insert(
                    route_part[1..route_part.len() - 1].to_owned(),
                    (*input_part).to_owned(),
                );
            } else if route_part != input_part {
                return None;
            }
        }
        return Some(captures);
    }
    let matched = pattern == "__lazygram_any__"
        || pattern == input
        || (event_kind == Some("message") && pattern == payload)
        || (pattern == "text"
            && !payload.starts_with('/')
            && (event_kind.is_none() || event_kind == Some("message")))
        || event_kind == Some(pattern)
        || pattern
            .split_once(':')
            .is_some_and(|(kind, value)| event_kind == Some(kind) && payload == value)
        || (pattern.starts_with("event:") && pattern.strip_prefix("event:") == event_kind);
    matched.then(HashMap::new)
}

fn expand_route_captures(value: &str, captures: &HashMap<String, String>) -> String {
    captures
        .iter()
        .fold(value.to_owned(), |value, (name, captured)| {
            value.replace(&format!("{{{name}}}"), captured)
        })
}

pub struct Vm<B: Bridge> {
    pub code: Bytecode,
    pub bridge: B,
    pub queue: VecDeque<String>,
}
impl<B: Bridge> Vm<B> {
    pub fn dispatch(&mut self, input: &str) -> Result<Option<String>, String> {
        let (_, payload) = event_parts(input);
        let mut matched = false;
        let mut block_output = None;
        let mut captures = HashMap::new();
        let mut i = 0;
        while i < self.code.ops.len() {
            match &self.code.ops[i] {
                Op::Match(p) => {
                    block_output = None;
                    if let Some(route_captures) = route_match(p, input) {
                        captures = route_captures;
                        matched = true;
                    } else {
                        captures.clear();
                        matched = false;
                    }
                }
                Op::Call { language, name } if matched => {
                    block_output = Some(self.bridge.call(language, name, payload)?);
                }
                Op::ApiCall { method, params } if matched => {
                    let params = params
                        .iter()
                        .map(|(name, value)| {
                            (name.clone(), expand_route_captures(value, &captures))
                        })
                        .collect::<Vec<_>>();
                    return Ok(Some(encode_api_action(method, &params)));
                }
                Op::ApiBatch(actions) if matched => {
                    let encoded = actions
                        .iter()
                        .map(|(method, params)| {
                            let params = params
                                .iter()
                                .map(|(name, value)| {
                                    (name.clone(), expand_route_captures(value, &captures))
                                })
                                .collect::<Vec<_>>();
                            hex_encode(&encode_api_action(method, &params))
                        })
                        .collect::<Vec<_>>();
                    return Ok(Some(format!("@batch|{}", encoded.join("|"))));
                }
                Op::ChannelSetup {
                    channel,
                    success,
                    error,
                } if matched => {
                    return Ok(Some(encode_channel_setup(
                        &expand_route_captures(channel, &captures),
                        &expand_route_captures(success, &captures),
                        &expand_route_captures(error, &captures),
                    )));
                }
                Op::Reply(msg) if matched => {
                    if msg.is_empty() {
                        return Ok(block_output.take());
                    }
                    return Ok(Some(expand_route_captures(msg, &captures)));
                }
                Op::Halt => matched = false,
                _ => {}
            }
            i += 1;
        }
        Ok(None)
    }
}

fn encode_api_action(method: &str, params: &[(String, String)]) -> String {
    let mut action = format!("@api|{method}");
    for (key, value) in params {
        action.push('|');
        action.push_str(key);
        action.push('=');
        action.push_str(&hex_encode(value));
    }
    action
}

fn encode_channel_setup(channel: &str, success: &str, error: &str) -> String {
    format!(
        "@channel_setup|channel={}|success={}|error={}",
        hex_encode(channel),
        hex_encode(success),
        hex_encode(error)
    )
}

fn hex_encode(value: &str) -> String {
    value
        .as_bytes()
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

#[derive(Default)]
pub struct PermissionSet {
    allowed: HashMap<String, bool>,
}
impl PermissionSet {
    pub fn allow(mut self, name: &str) -> Self {
        self.allowed.insert(name.into(), true);
        self
    }
    pub fn check(&self, name: &str) -> bool {
        *self.allowed.get(name).unwrap_or(&false)
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    struct B;
    impl Bridge for B {
        fn call(&mut self, _: &str, _: &str, _: &str) -> Result<String, String> {
            Ok("ok".into())
        }
    }
    #[test]
    fn parses_and_runs() {
        let p = parse("/start \"Hello\"\ntext \"Echo: {text}\"").unwrap();
        let c = compile(&p).unwrap();
        let mut v = Vm {
            code: c,
            bridge: B,
            queue: VecDeque::new(),
        };
        assert_eq!(v.dispatch("/start").unwrap(), Some("Hello".into()));
        assert_eq!(v.dispatch("hi").unwrap(), Some("Echo: {text}".into()));
    }

    #[test]
    fn checked_in_shortest_syntax_example_parses_and_compiles() {
        let program = parse(include_str!("../../../examples/shortest-syntax.lz")).unwrap();
        assert_eq!(program.routes.len(), 24);
        assert_eq!(program.blocks.len(), 1);
        compile(&program).unwrap();
    }

    #[test]
    fn canonical_send_route_builds_compact_inline_keyboard_markup() {
        let program = parse("/send \"Choose\" [Yes:yes]").unwrap();
        let route = &program.routes[0];
        assert!(route.reply.is_empty());
        let Target::Api { method, params } = &route.target else {
            panic!("expected compact keyboard to compile as a Telegram API action");
        };
        assert_eq!(method, "sendMessage");
        assert!(params.contains(&("text".into(), "Choose".into())));
        assert!(params.contains(&(
            "reply_markup".into(),
            "{\"inline_keyboard\":[[{\"text\":\"Yes\",\"callback_data\":\"yes\"}]]}".into()
        )));
        assert!(compile(&program).is_ok());
    }

    #[test]
    fn single_language_block_is_a_catch_all_bot() {
        let p = parse("@lua bot { print('ok') }").unwrap();
        let permissions = PermissionSet::default().allow("block.lua.bot");
        let c = compile_with_permissions(&p, &permissions).unwrap();
        let mut v = Vm {
            code: c,
            bridge: B,
            queue: VecDeque::new(),
        };
        assert_eq!(
            v.dispatch("event:message:hello").unwrap(),
            Some("ok".into())
        );
    }

    #[test]
    fn language_block_route_can_return_dynamic_output() {
        let p = parse("/start lua:reply\n@lua reply { print('dynamic') }").unwrap();
        let permissions = PermissionSet::default().allow("block.lua.reply");
        let c = compile_with_permissions(&p, &permissions).unwrap();
        let mut v = Vm {
            code: c,
            bridge: B,
            queue: VecDeque::new(),
        };
        assert_eq!(v.dispatch("/start").unwrap(), Some("ok".into()));
    }

    #[test]
    fn permission_validation_rejects_ungranted_blocks_and_duplicates() {
        let duplicate = parse("/start \"one\"\n/start \"two\"").unwrap_err();
        assert!(duplicate
            .iter()
            .any(|d| d.message.contains("duplicate route")));
        let p = parse("/start go:pay\n@go pay {\n}\n").unwrap();
        let err = compile_with_permissions(&p, &PermissionSet::default()).unwrap_err();
        assert!(err.iter().any(|d| d.message.contains("permission denied")));
        let allowed = PermissionSet::default().allow("block.go.pay");
        assert!(compile_with_permissions(&p, &allowed).is_ok());
    }

    #[test]
    fn permission_validation_accepts_typescript_when_allowed() {
        let p = parse("/start ts:reply\n@ts reply {\n}\n").unwrap();
        let permissions = PermissionSet::default().allow("block.ts.reply");
        assert!(compile_with_permissions(&p, &permissions).is_ok());
    }

    #[test]
    fn python_is_not_a_language_alias_for_py() {
        let errors = parse("/start python:reply\n@python reply {\n}\n").unwrap_err();
        assert!(errors
            .iter()
            .any(|error| error.message.contains("supported names are")));

        let py = parse("/start py:reply\n@py reply {\n}\n").unwrap();
        let py_permissions = PermissionSet::default().allow("block.py.reply");
        assert!(compile_with_permissions(&py, &py_permissions).is_ok());
    }

    #[test]
    fn shortest_route_syntax_is_normalized() {
        let p = parse("/start \"Hello\"\n/help \"Help\"\ntext \"Echo: {text}\"").unwrap();
        assert_eq!(p.routes[0].pattern, "/start");
        assert_eq!(p.routes[1].reply, "Help");
        assert_eq!(p.routes[2].pattern, "text");
    }

    #[test]
    fn method_free_shortest_syntax_infers_methods_and_parameters() {
        let source = r#"
/start "Hello"
/photo "Photo" https://example.com/photo.jpg
/document "Manual" ./assets/manual.pdf
/location 16.8409 96.1735
/help "Help" HTML mute
/pin "Hello" HTML pin
/quiet-pin "Hello" HTML mute pin
/edit "Updated" 12345 7
/poll "Tea?" [Yes, No]
/reply "Reply to the incoming message"
/forward
/copy
/album [photo:https://example.com/a.jpg, video:BAACAg]
/welcome "Welcome" | photo:https://example.com/a.jpg "A photo"
callback_query "Received"
inline_query []
/webhook https://example.com/hook
/off
/send "Hello"
/ban 67890
/count 12345
"#;
        let program = parse(source).unwrap();
        assert_eq!(program.routes.len(), 21);
        let methods: Vec<&str> = program
            .routes
            .iter()
            .map(|route| match &route.target {
                Target::Api { method, .. } => method.as_str(),
                Target::Batch(actions) => {
                    if route.pattern == "/welcome" {
                        assert_eq!(actions[0].0, "sendMessage");
                        assert_eq!(actions[1].0, "sendPhoto");
                    } else if route.pattern == "/pin" || route.pattern == "/quiet-pin" {
                        assert_eq!(actions[0].0, "sendMessage");
                        assert_eq!(actions[1].0, "pinChatMessage");
                    } else {
                        panic!("unexpected batch route: {}", route.pattern)
                    }
                    "batch"
                }
                Target::Inline(_) if route.pattern == "/start" => "inline",
                target => panic!("unexpected target for {}: {target:?}", route.pattern),
            })
            .collect();
        assert_eq!(methods[0], "inline");
        assert_eq!(methods[1], "sendPhoto");
        assert_eq!(methods[2], "sendDocument");
        assert_eq!(methods[3], "sendLocation");
        assert_eq!(methods[4], "sendMessage");
        assert_eq!(methods[7], "editMessageText");
        assert_eq!(methods[8], "sendPoll");
        assert_eq!(methods[9], "sendMessage");
        assert_eq!(methods[10], "forwardMessage");
        assert_eq!(methods[11], "copyMessage");
        assert_eq!(methods[12], "sendMediaGroup");
        assert_eq!(methods[14], "answerCallbackQuery");
        assert_eq!(methods[15], "answerInlineQuery");
        assert_eq!(methods[16], "setWebhook");
        assert_eq!(methods[17], "deleteWebhook");
        assert_eq!(methods[18], "sendMessage");
        assert_eq!(methods[19], "banChatMember");
        assert_eq!(methods[20], "getChatMemberCount");
        assert!(compile(&program).is_ok());

        let Target::Api { params, .. } = &program.routes[1].target else {
            unreachable!();
        };
        assert!(params.contains(&("photo".into(), "https://example.com/photo.jpg".into())));
        assert!(params.contains(&("caption".into(), "Photo".into())));
        let Target::Api { params, .. } = &program.routes[2].target else {
            unreachable!();
        };
        assert!(params.contains(&("document".into(), "file(\"./assets/manual.pdf\")".into())));
        assert!(params.contains(&("caption".into(), "Manual".into())));
        let Target::Api { params, .. } = &program.routes[9].target else {
            unreachable!();
        };
        assert!(params.iter().any(|(name, value)| {
            name == "reply_parameters" && value == "{\"message_id\":{message_id}}"
        }));
    }

    #[test]
    fn empty_updates_alias_and_poll_route_are_unambiguous() {
        let program = parse(
            "/start \"Replying in chat {chat_id}: {text}\"\n/updates\n/poll \"Tea?\" [Yes, No]\ntext \"You wrote: {text}\"",
        )
        .unwrap();
        let Target::Api { method, params } = &program.routes[1].target else {
            panic!("expected getUpdates API action");
        };
        assert_eq!(method, "getUpdates");
        assert!(params.is_empty());
        assert!(
            matches!(program.routes[2].target, Target::Api { ref method, .. } if method == "sendPoll")
        );
        assert_eq!(
            program.routes[0].reply,
            "Replying in chat {chat_id}: {text}"
        );
        assert_eq!(program.routes[3].reply, "You wrote: {text}");
        assert!(compile(&program).is_ok());
    }

    #[test]
    fn every_generated_api_method_has_one_canonical_method_free_route() {
        let aliases = api_route_aliases();
        assert_eq!(aliases.len() + 2, api_schema::API_METHODS.len());
        let unique_routes: std::collections::HashSet<&str> =
            aliases.iter().map(|(route, _)| route.as_str()).collect();
        let unique_methods: std::collections::HashSet<&str> =
            aliases.iter().map(|(_, method)| *method).collect();
        assert_eq!(unique_routes.len(), aliases.len(), "route alias collision");
        assert_eq!(unique_methods.len() + 2, api_schema::API_METHODS.len());
        for method in api_schema::API_METHODS {
            let event_specific = matches!(*method, "answerCallbackQuery" | "answerInlineQuery");
            assert_eq!(
                unique_methods.contains(method),
                !event_specific,
                "incorrect canonical route coverage for {method}"
            );
        }
        assert_eq!(api_method_for_route("poll"), Some("sendPoll"));
        assert_eq!(api_method_for_route("updates"), Some("getUpdates"));
        assert_eq!(api_method_for_route("callback-query"), None);

        for (alias, expected_method) in aliases {
            let pattern = format!("/{alias}");
            let target = parse_shortest_route_target(&pattern, "")
                .unwrap_or_else(|| panic!("missing canonical route: {pattern}"));
            let Target::Api { method, .. } = target else {
                panic!("canonical route did not produce an API action: {pattern}");
            };
            assert_eq!(method, expected_method, "wrong method for {pattern}");

            let required_arguments = api_schema::API_REQUIRED_PARAMETERS
                .iter()
                .filter(|(required_method, parameter)| {
                    *required_method == expected_method && *parameter != "chat_id"
                })
                .count();
            let action = vec!["x"; required_arguments].join(" ");
            let parsed = parse_shortest_route_target(&pattern, &action)
                .unwrap_or_else(|| panic!("positional values rejected for {pattern}"));
            let Target::Api { method, params } = parsed else {
                panic!("positional route did not produce an API action: {pattern}");
            };
            let mut errors = Vec::new();
            validate_api_action(&method, &params, 1, &mut errors);
            assert!(
                errors.is_empty(),
                "{pattern} failed schema validation: {errors:?}"
            );

            let wrapper = format!("{pattern} {expected_method}()");
            assert!(
                parse(&wrapper).is_err(),
                "duplicate wrapper accepted: {wrapper}"
            );
        }

        for (pattern, action, expected_method) in [
            ("callback_query", "\"Received\"", "answerCallbackQuery"),
            ("inline_query", "[]", "answerInlineQuery"),
        ] {
            let target = parse_shortest_route_target(pattern, action)
                .unwrap_or_else(|| panic!("missing event-specific route: {pattern}"));
            assert!(matches!(target, Target::Api { ref method, .. } if method == expected_method));
        }
    }

    #[test]
    fn separator_based_quoted_replies_are_rejected() {
        assert!(parse("/start > \"Hello\"").is_err());
        assert!(parse("/start => \"Hello\"").is_err());
        assert!(parse("route /start \"Hello\"").is_err());
        assert!(parse("handle /start \"Hello\"").is_err());
        assert!(parse("on /start \"Hello\"").is_err());
        assert!(parse("event:inline_query \"Hello\"").is_err());
    }

    #[test]
    fn edit_shortcut_accepts_username_chat_targets_and_inline_targets() {
        for source in [
            "/edit \"Updated\" @mychannel 7",
            "/edit \"Updated\" 7 @mychannel",
            "/edit \"Updated\" 12345 7",
            "/edit \"Updated\" 7 12345",
        ] {
            let program = parse(source).unwrap();
            let Target::Api { method, params } = &program.routes[0].target else {
                panic!("expected edit API action for {source}");
            };
            assert_eq!(method, "editMessageText");
            let expected_chat = if source.contains("@mychannel") {
                "@mychannel"
            } else {
                "12345"
            };
            assert!(params.contains(&("chat_id".into(), expected_chat.into())));
            assert!(params.contains(&("message_id".into(), "7".into())));
            assert!(compile(&program).is_ok());
        }

        let program = parse("/edit \"Updated\" inline-message-id").unwrap();
        let Target::Api { params, .. } = &program.routes[0].target else {
            panic!("expected inline edit API action");
        };
        assert!(params.contains(&("inline_message_id".into(), "inline-message-id".into())));
        assert!(compile(&program).is_ok());
    }

    #[test]
    fn location_shortest_arguments_are_latitude_then_longitude() {
        let program = parse("/location 16.8409 96.1735").unwrap();
        let Target::Api {
            method: location_method,
            params: location_params,
        } = &program.routes[0].target
        else {
            panic!("expected location API action");
        };
        assert_eq!(location_method, "sendLocation");
        assert!(location_params.contains(&("latitude".into(), "16.8409".into())));
        assert!(location_params.contains(&("longitude".into(), "96.1735".into())));
        assert!(compile(&program).is_ok());
    }

    #[test]
    fn reply_forward_and_copy_shortcuts_use_current_update_context() {
        let program = parse("/reply \"Hello\"\n/forward\n/copy").unwrap();
        let Target::Api { method, params } = &program.routes[0].target else {
            panic!("expected reply API action");
        };
        assert_eq!(method, "sendMessage");
        assert!(params
            .iter()
            .any(|(key, value)| key == "reply_parameters"
                && value == "{\"message_id\":{message_id}}"));
        let Target::Api { method, params } = &program.routes[1].target else {
            panic!("expected forward API action");
        };
        assert_eq!(method, "forwardMessage");
        assert!(params.contains(&("from_chat_id".into(), "{chat_id}".into())));
        assert!(params.contains(&("message_id".into(), "{message_id}".into())));
        let Target::Api { method, .. } = &program.routes[2].target else {
            panic!("expected copy API action");
        };
        assert_eq!(method, "copyMessage");
        assert!(compile(&program).is_ok());
    }

    #[test]
    fn shortest_media_sequence_compiles_as_a_sequential_batch() {
        let program =
            parse("/start \"Welcome\" | photo:https://example.com/a.jpg \"A photo\"").unwrap();
        let Target::Batch(actions) = &program.routes[0].target else {
            panic!("expected a batch target");
        };
        assert_eq!(actions.len(), 2);
        assert_eq!(actions[0].0, "sendMessage");
        assert_eq!(actions[1].0, "sendPhoto");
        let mut vm = Vm {
            code: compile(&program).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        assert!(vm
            .dispatch("/start")
            .unwrap()
            .unwrap()
            .starts_with("@batch|"));
    }

    #[test]
    fn mixed_media_group_shorthand_serializes_typed_input_media() {
        let program = parse("/album [photo:https://example.com/a.jpg, video:BAACAg]").unwrap();
        let Target::Api { method, params } = &program.routes[0].target else {
            panic!("expected media group API action");
        };
        assert_eq!(method, "sendMediaGroup");
        assert!(params.iter().any(|(key, value)| key == "media" && value == "[{\"type\":\"photo\",\"media\":\"https://example.com/a.jpg\"},{\"type\":\"video\",\"media\":\"BAACAg\"}]"));
        assert!(compile(&program).is_ok());
    }

    #[test]
    fn bare_reply_modifiers_support_markdown_html_mute_and_pin() {
        let program = parse(
            "/a \"Hello\" MARKDOWN mute\n/b \"Hello\" HTML mute\n/c \"Hello\" HTML pin\n/d \"Hello\" HTML mute pin",
        )
        .unwrap();
        for (route, expected_parse_mode, expected_mute) in [
            (&program.routes[0], "Markdown", true),
            (&program.routes[1], "HTML", true),
        ] {
            let Target::Api { params, .. } = &route.target else {
                panic!("expected direct sendMessage action");
            };
            assert!(params.contains(&("parse_mode".into(), expected_parse_mode.into())));
            assert_eq!(
                params
                    .iter()
                    .any(|(key, value)| key == "disable_notification" && value == "true"),
                expected_mute
            );
        }
        for route in [&program.routes[2], &program.routes[3]] {
            let Target::Batch(actions) = &route.target else {
                panic!("expected send-then-pin action sequence");
            };
            assert_eq!(actions.len(), 2);
            assert_eq!(actions[1].0, "pinChatMessage");
            assert!(actions[1]
                .1
                .contains(&("message_id".into(), "{last_message_id}".into())));
        }
        let Target::Batch(actions) = &program.routes[3].target else {
            unreachable!();
        };
        assert!(actions[1]
            .1
            .contains(&("disable_notification".into(), "true".into())));
        assert!(compile(&program).is_ok());
    }

    #[test]
    fn send_route_accepts_html_mute_and_pin_in_any_order() {
        for suffix in [
            "HTML mute pin",
            "mute HTML pin",
            "mute pin HTML",
            "HTML pin mute",
            "pin mute HTML",
            "pin HTML mute",
        ] {
            let source = format!("/send \"Hello\" {suffix}");
            let program = parse(&source).unwrap_or_else(|errors| panic!("{source}: {errors:?}"));
            let Target::Batch(actions) = &program.routes[0].target else {
                panic!("expected send-then-pin batch for {source}");
            };
            assert_eq!(actions.len(), 2, "{source}");
            assert_eq!(actions[0].0, "sendMessage", "{source}");
            assert_eq!(actions[1].0, "pinChatMessage", "{source}");
            assert!(
                actions[0].1.contains(&("parse_mode".into(), "HTML".into())),
                "{source}"
            );
            assert!(
                actions[0]
                    .1
                    .contains(&("disable_notification".into(), "true".into())),
                "{source}"
            );
            assert!(
                actions[1]
                    .1
                    .contains(&("disable_notification".into(), "true".into())),
                "{source}"
            );
            assert!(compile(&program).is_ok(), "{source}");
        }
    }

    #[test]
    fn action_shortcuts_map_to_canonical_targets() {
        let p = parse("/send \"Hello\"\n/reply \"Hi\"").unwrap();
        assert!(
            matches!(p.routes[0].target, Target::Api { ref method, .. } if method == "sendMessage")
        );
        let Target::Api { method, params } = &p.routes[1].target else {
            panic!("expected threaded reply API target");
        };
        assert_eq!(method, "sendMessage");
        assert!(params.iter().any(|(name, _)| name == "reply_parameters"));
    }

    #[test]
    fn updates_and_webhook_shortcuts_map_to_canonical_methods() {
        let p = parse("/updates\n/webhook https://example.com/hook\n/off").unwrap();
        assert!(
            matches!(p.routes[0].target, Target::Api { ref method, .. } if method == "getUpdates")
        );
        assert!(
            matches!(p.routes[1].target, Target::Api { ref method, .. } if method == "setWebhook")
        );
        assert!(
            matches!(p.routes[2].target, Target::Api { ref method, .. } if method == "deleteWebhook")
        );
    }

    #[test]
    fn duplicate_explicit_shortcut_wrappers_are_rejected() {
        for source in [
            "/reply reply(\"Reply to the incoming message\")",
            "/forward forward()",
            "/copy copy()",
            "/photo sendPhoto(https://example.com/photo.jpg, \"Photo\")",
            "/document sendDocument(./assets/manual.pdf, \"Manual\")",
            "/location sendLocation(16.8409, 96.1735)",
            "/edit editMessageText(\"Updated\", 12345, 7)",
            "/poll sendPoll(\"Tea?\", [Yes, No])",
            "/poll poll()",
            "/webhook webhook(\"https://example.com/hook\")",
            "/off unwebhook()",
            "/send send_message(\"Hello\")",
            "/ban kickChatMember(67890)",
            "/count getChatMembersCount(12345)",
            "callback_query answerCallbackQuery(\"{callback_query_id}\", \"Received\")",
            "inline_query answerInlineQuery(\"{inline_query_id}\", [])",
            "/welcome sendMessage(\"Welcome\"); sendPhoto(https://example.com/a.jpg, \"A photo\")",
            "/start sendMessage(\"Hello\")",
        ] {
            assert!(
                parse(source).is_err(),
                "accepted duplicate syntax: {source}"
            );
        }

        for source in [
            "/custom reply(\"Reply to the incoming message\")",
            "/custom forward()",
            "/custom copy()",
            "/custom send_message(\"Hello\")",
        ] {
            assert!(
                parse(source).is_err(),
                "accepted removed helper alias: {source}"
            );
        }

        assert!(parse("/reply \"Reply to the incoming message\"").is_ok());
    }

    #[test]
    fn telegram_legacy_aliases_normalize_without_changing_ll_api_schema() {
        let p = parse("/ban 2\n/count 1").unwrap();
        assert!(
            matches!(p.routes[0].target, Target::Api { ref method, .. } if method == "banChatMember")
        );
        assert!(
            matches!(p.routes[1].target, Target::Api { ref method, .. } if method == "getChatMemberCount")
        );
        assert_eq!(
            normalize_telegram_type_name("KeyboardButtonRequestUser"),
            "KeyboardButtonRequestUsers"
        );
        assert_eq!(
            normalize_telegram_field_name("KeyboardButton", "request_user"),
            ("request_users", true)
        );
        assert_eq!(
            normalize_telegram_field_name("KeyboardButton", "request_users"),
            ("request_users", false)
        );
    }

    #[test]
    fn unnamed_language_blocks_are_rejected() {
        assert!(parse("@go {\nprintln!(\"ok\");\n}").is_err());
        assert!(parse("go {\nprintln!(\"ok\");\n}").is_err());
    }

    #[test]
    fn block_dependencies_are_declared_generically() {
        let p = parse("@py bot requires example-package>=1, another-package {\nprint(\"ok\")\n}")
            .unwrap();
        assert_eq!(
            p.blocks[0].dependencies,
            ["example-package>=1", "another-package"]
        );
    }

    #[test]
    fn shortest_text_route_preserves_placeholders_for_runtime_expansion() {
        let p = parse("text \"Hello {text}\"").unwrap();
        assert!(matches!(p.routes[0].target, Target::Inline(_)));
        let mut vm = Vm {
            code: compile(&p).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        assert_eq!(vm.dispatch("hello").unwrap(), Some("Hello {text}".into()));
    }

    #[test]
    fn shortest_command_route_captures_named_arguments() {
        let p = parse("/set {channel} \"Configured {channel}\"").unwrap();
        let mut vm = Vm {
            code: compile(&p).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        assert_eq!(
            vm.dispatch("event:message:/set @mychannel").unwrap(),
            Some("Configured @mychannel".into())
        );
        assert_eq!(
            vm.dispatch("event:message:/set -1001234567890").unwrap(),
            Some("Configured -1001234567890".into())
        );
        assert_eq!(vm.dispatch("event:message:/set").unwrap(), None);
    }

    #[test]
    fn channel_setup_route_emits_success_and_error_payloads() {
        let p = parse("/set {channel} \"Configured {channel}\" \"Failed {channel}\"").unwrap();
        assert!(matches!(p.routes[0].target, Target::ChannelSetup { .. }));
        let mut vm = Vm {
            code: compile(&p).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        let expected = format!(
            "@channel_setup|channel={}|success={}|error={}",
            hex_encode("@mychannel"),
            hex_encode("Configured @mychannel"),
            hex_encode("Failed @mychannel")
        );
        assert_eq!(
            vm.dispatch("event:message:/set @mychannel").unwrap(),
            Some(expected)
        );
    }

    #[test]
    fn shortest_api_route_preserves_placeholders_for_runtime_expansion() {
        let p = parse("/send \"Hello {text} in {chat_id}\"").unwrap();
        let mut vm = Vm {
            code: compile(&p).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        let expected = format!(
            "@api|sendMessage|text={}",
            hex_encode("Hello {text} in {chat_id}")
        );
        assert_eq!(vm.dispatch("/send").unwrap(), Some(expected));
    }

    #[test]
    fn api_prefixes_are_not_valid_action_syntax() {
        assert!(parse("/start api.sendMessage(text=\"Hello\")").is_err());
        assert!(parse("/start api sendMessage(text=\"Hello\")").is_err());
        assert!(parse("/start > api.sendMessage(text=\"Hello\")").is_err());
        assert!(parse("route /start sendMessage(\"Hello\")").is_err());
        assert!(parse("handle /start sendMessage(\"Hello\")").is_err());
        assert!(parse("on /start sendMessage(\"Hello\")").is_err());
    }

    #[test]
    fn shortest_photo_action_is_normalized() {
        let p = parse("/photo \"Photo\" url").unwrap();
        assert!(matches!(p.routes[0].target, Target::Api { .. }));
    }

    #[test]
    fn media_caption_shortcuts_have_one_canonical_caption_first_order() {
        for source in [
            "/photo \"Photo\" https://example.com/photo.jpg",
            "/photo \"Photo\" ./assets/photo.jpg",
            "/document \"Manual\" ./assets/manual.pdf",
        ] {
            assert!(
                parse(source).is_ok(),
                "canonical media form rejected: {source}"
            );
        }
        assert!(
            parse("/photo https://example.com/photo.jpg \"Photo\"").is_err(),
            "reversed media/caption order should be rejected"
        );
    }

    #[test]
    fn shortest_syntax_rejects_method_wrappers_and_named_parameters() {
        for source in [
            "/start sendMessage(\"Hello\")",
            "/location latitude=16.8409 longitude=96.1735",
            "/edit \"Updated\" inline_message_id=abc",
        ] {
            assert!(
                parse(source).is_err(),
                "non-shortest form accepted: {source}"
            );
        }
    }

    #[test]
    fn api_validation_diagnostics_report_the_route_source_line() {
        let program = parse("/start \"ok\"\n/ban").unwrap();
        let errors = compile(&program).unwrap_err();
        assert!(
            errors.iter().any(|error| {
                error.line == 2 && error.message.contains("missing required parameter user_id")
            }),
            "missing route-line diagnostic: {errors:?}"
        );
    }

    #[test]
    fn escaped_and_nested_api_values_are_preserved() {
        let p = parse(
            r#"/send "say \"hi\" > {text}" {"inline_keyboard":[[{"text":"Yes","callback_data":"yes"}]]}"#,
        )
        .unwrap();
        let Target::Api { params, .. } = &p.routes[0].target else {
            panic!("expected api target");
        };
        assert_eq!(params[0].1, "say \"hi\" > {text}");
        assert!(params[1].1.contains("\"callback_data\":\"yes\""));
    }
    #[test]
    fn malformed_quoted_api_value_is_a_diagnostic() {
        let errors = parse("/x sendMessage(\"unterminated)").unwrap_err();
        assert!(errors
            .iter()
            .any(|error| error.message.contains("expected route or language block")));
    }
    #[test]
    fn escaped_reply_literal_is_decoded() {
        let p = parse(r#"/x "line 1\n\"quoted\"\\""#).unwrap();
        assert_eq!(p.routes[0].reply, "line 1\n\"quoted\"\\");
    }
    #[test]
    fn multiline_string_is_not_confused_with_a_multiline_api_call() {
        let p = parse("/x \"first\nsecond\"").unwrap();
        assert_eq!(p.routes[0].reply, "first\nsecond");
        assert_eq!(p.routes[0].line, 1);
    }
    #[test]
    fn nested_language_braces_and_braces_in_strings_are_preserved() {
        let p = parse("@js run {\nfunction run() { return \"}\"; }\n}\n/x js:run").unwrap();
        assert_eq!(p.blocks.len(), 1);
        assert!(p.blocks[0].source.contains("return \"}\";"));
        assert_eq!(p.routes[0].line, 4);
    }
    #[test]
    fn indented_block_preserves_first_source_line() {
        let p = parse("  @py run {\nfirst = '}';\n}\n/x py:run").unwrap();
        assert_eq!(p.blocks[0].source, "first = '}';");
    }
    #[test]
    fn trailing_tokens_after_block_are_rejected() {
        let errors = parse("@py run {\npass\n} trailing\n").unwrap_err();
        assert_eq!(errors[0].line, 1);
    }
    #[test]
    fn extra_language_declaration_syntax_is_rejected() {
        let errors = parse("@js run extra {\n}\n").unwrap_err();
        assert_eq!(errors[0].line, 1);
        assert!(errors[0].message.contains("dependencies must use"));
    }
    #[test]
    fn positional_values_modifiers_and_json_markup_are_supported() {
        let p = parse(
            "/send \"a\" HTML mute {\"inline_keyboard\": [[{\"text\": \"ok\", \"callback_data\": \"yes\"}]]}",
        )
        .unwrap();
        let Target::Api { params, .. } = &p.routes[0].target else {
            panic!("expected API target");
        };
        assert!(params.contains(&("text".into(), "a".into())));
        assert!(params.contains(&("parse_mode".into(), "HTML".into())));
        assert!(params.contains(&("disable_notification".into(), "true".into())));
        assert!(params.iter().any(|(key, value)| {
            key == "reply_markup" && value.contains("\"callback_data\": \"yes\"")
        }));
        assert!(compile(&p).is_ok());
        assert!(parse("/send text=\"a\"").is_err());
    }

    #[test]
    fn post_route_targets_configured_channel_and_preserves_html_formatting() {
        let p = parse(
            r#"/post "<b>Movie Title</b>
<blockquote expandable>1st Line
2nd Line
3rd Line
4th Line
5th Line</blockquote>
<a href=\"https://example.com\">Trailer</a>" HTML"#,
        )
        .unwrap();
        let Target::Api { method, params } = &p.routes[0].target else {
            panic!("expected channel post API target");
        };
        assert_eq!(method, "sendMessage");
        assert!(params.iter().any(|(key, value)| {
            key == "text" && value.contains("<b>Movie Title</b>")
        }));
        assert!(params.contains(&("parse_mode".into(), "HTML".into())));
        assert!(params.contains(&(
            "chat_id".into(),
            "{configured_channel_id}".into()
        )));
        assert!(compile(&p).is_ok());
    }

    #[test]
    fn richpost_route_targets_configured_channel_with_rich_html() {
        let p = parse(r#"/richpost "<table bordered><tr><th>Title</th></tr><tr><td>Movie</td></tr></table>""#)
            .unwrap();
        let Target::Api { method, params } = &p.routes[0].target else {
            panic!("expected rich message API target");
        };
        assert_eq!(method, "sendRichMessage");
        assert!(params.iter().any(|(key, value)| {
            key == "rich_message" && value.contains("\"html\":") && value.contains("<table")
        }));
        assert!(params.contains(&(
            "chat_id".into(),
            "{configured_channel_id}".into()
        )));
        assert!(compile(&p).is_ok());
    }

    #[test]
    fn callback_query_event_shorthand_matches() {
        let p = parse("callback_query \"clicked\" alert").unwrap();
        let Target::Api { params, .. } = &p.routes[0].target else {
            panic!("expected callback answer action");
        };
        assert!(params.contains(&("show_alert".into(), "true".into())));
        let mut vm = Vm {
            code: compile(&p).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        assert!(vm
            .dispatch("event:callback_query:approve")
            .unwrap()
            .unwrap()
            .starts_with("@api|answerCallbackQuery|"));
    }

    #[test]
    fn generic_event_names_and_payload_filters_match() {
        let p = parse(
            "inline_query \"Inline\"\nshipping_query \"Shipping\"\ncallback_query:approve \"Approved\"",
        )
        .unwrap();
        let mut vm = Vm {
            code: compile(&p).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        assert_eq!(
            vm.dispatch("event:inline_query:search").unwrap(),
            Some("Inline".into())
        );
        assert_eq!(
            vm.dispatch("event:shipping_query:invoice").unwrap(),
            Some("Shipping".into())
        );
        assert!(vm
            .dispatch("event:callback_query:approve")
            .unwrap()
            .unwrap()
            .starts_with("@api|answerCallbackQuery|"));
        assert_eq!(vm.dispatch("event:callback_query:reject").unwrap(), None);
    }

    #[test]
    fn text_route_does_not_capture_callback_events() {
        let p =
            parse("text \"Normal message\"\n/start \"Welcome\"\ncallback_query \"Button clicked\"")
                .unwrap();
        let mut vm = Vm {
            code: compile(&p).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        assert!(vm
            .dispatch("event:callback_query:approve")
            .unwrap()
            .unwrap()
            .starts_with("@api|answerCallbackQuery|"));
        assert_eq!(
            vm.dispatch("ordinary message").unwrap(),
            Some("Normal message".into())
        );
    }

    #[test]
    fn text_route_does_not_capture_command_routes() {
        let p = parse("text \"Normal message\"\n/start \"Welcome\"").unwrap();
        let mut vm = Vm {
            code: compile(&p).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        assert_eq!(vm.dispatch("/start").unwrap(), Some("Welcome".into()));
    }

    #[test]
    fn message_event_envelope_preserves_command_and_text_routing() {
        let p =
            parse("text \"Echo: {text}\"\n/start \"Welcome\"\ncallback_query \"Clicked\"\ninline_query \"Inline\"")
                .unwrap();
        let mut vm = Vm {
            code: compile(&p).unwrap(),
            bridge: B,
            queue: VecDeque::new(),
        };
        assert_eq!(
            vm.dispatch("event:message:/start").unwrap(),
            Some("Welcome".into())
        );
        assert_eq!(
            vm.dispatch("event:message:hello").unwrap(),
            Some("Echo: {text}".into())
        );
        assert!(vm
            .dispatch("event:callback_query:approve")
            .unwrap()
            .unwrap()
            .starts_with("@api|answerCallbackQuery|"));
        assert_eq!(
            vm.dispatch("event:inline_query:search").unwrap(),
            Some("Inline".into())
        );
    }

    #[test]
    fn lir_and_memory_primitives_are_safe() {
        let code = compile(&parse("/x \"ok\"").unwrap()).unwrap();
        assert_eq!(to_lir(&code).blocks[0].label, "entry");
        validate_bytecode(&code).unwrap();
        let mut stack = Stack::default();
        stack.push("value");
        assert_eq!(stack.pop().as_deref(), Some("value"));
        let mut heap = Heap::default();
        let address = heap.alloc("object");
        assert_eq!(heap.get(address), Some("object"));
        heap.release(address);
        assert_eq!(heap.get(address), None);
    }
}
