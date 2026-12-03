package api

// NormalizeTelegramMethod maps Telegram-documented legacy method names to the
// current canonical names. This layer is intentionally separate from the
// remote ll-tg/api schema and is applied only at the request boundary.
func NormalizeTelegramMethod(method string) string {
	switch method {
	case "kickChatMember":
		return "banChatMember"
	case "getChatMembersCount":
		return "getChatMemberCount"
	default:
		return method
	}
}

// NormalizeTelegramTypeName returns the current canonical type name for a
// documented legacy type name. It is provided for adapters that serialize
// nested Telegram objects; generated models remain canonical.
func NormalizeTelegramTypeName(name string) string {
	if name == "KeyboardButtonRequestUser" {
		return "KeyboardButtonRequestUsers"
	}
	return name
}

// NormalizeTelegramFieldName returns the canonical object field and whether a
// documented legacy alias was used.
func NormalizeTelegramFieldName(owner, field string) (string, bool) {
	if owner == "KeyboardButton" && field == "request_user" {
		return "request_users", true
	}
	return field, false
}
