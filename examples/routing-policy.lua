-- Optional Lua policy hooks. Go remains authoritative for TLS, size,
-- Telegram API validation, durable queueing, and global rate limits.
function transform(update)
  if update.message and update.message.text then
    update.message.text = string.gsub(update.message.text, "^%s+", "")
  end
  return update
end

function route(update)
  if update.message and update.message.text == "/maintenance" then
    return { allow = false, handler = "maintenance" }
  end
  return { allow = true, priority = 0 }
end

function authorize(input)
  return input.capability == "telegram.receive"
end

function rate(input)
  return { allow = true, bucket = "telegram", cost = 1 }
end
