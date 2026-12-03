package api

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

func jsonObjectParams(payload any) (map[string]string, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode object: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, fmt.Errorf("expected a JSON object: %w", err)
	}
	if fields == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}
	params := make(map[string]string, len(fields))
	for name, raw := range fields {
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			params[name] = text
		} else {
			params[name] = string(raw)
		}
	}
	return params, nil
}

// ValidateMethodParams enforces deterministic documented Telegram limits.
// Permissions, flood limits, deadlines, and chat state remain runtime concerns.
func ValidateMethodParams(method string, params map[string]string) error {
	if params == nil {
		return nil
	}
	switch method {
	case "getUpdates":
		if err := boundedInt(params, "limit", 1, 100); err != nil {
			return err
		}
		if err := minimumInt(params, "timeout", 0); err != nil {
			return err
		}
	case "setWebhook":
		if err := boundedInt(params, "max_connections", 1, 100); err != nil {
			return err
		}
		if err := validateWebhook(params); err != nil {
			return err
		}
	case "sendMessage", "editMessageText":
		if err := boundedText(params, "text", 1, 4096); err != nil {
			return err
		}
		if method == "editMessageText" {
			if err := validateChatOrInline(params); err != nil {
				return err
			}
		}
	case "sendPhoto", "sendAudio", "sendDocument", "sendVideo", "sendAnimation", "sendVoice":
		if err := boundedText(params, "caption", 0, 1024); err != nil {
			return err
		}
	case "editMessageCaption":
		if err := boundedText(params, "caption", 0, 1024); err != nil {
			return err
		}
		if err := validateChatOrInline(params); err != nil {
			return err
		}
	case "answerCallbackQuery":
		if err := boundedText(params, "text", 0, 200); err != nil {
			return err
		}
		if err := minimumInt(params, "cache_time", 0); err != nil {
			return err
		}
	case "sendMediaGroup":
		if err := collectionLimit(params, "media", 2, 10); err != nil {
			return err
		}
		if err := validateMediaGroup(params); err != nil {
			return err
		}
	case "answerInlineQuery":
		if err := collectionLimit(params, "results", 0, 50); err != nil {
			return err
		}
		if err := boundedText(params, "next_offset", 0, 64); err != nil {
			return err
		}
	case "sendPoll":
		if err := boundedText(params, "question", 1, 300); err != nil {
			return err
		}
		if err := collectionLimit(params, "options", 2, 10); err != nil {
			return err
		}
		if err := boundedText(params, "explanation", 0, 200); err != nil {
			return err
		}
		if err := boundedInt(params, "open_period", 5, 600); err != nil {
			return err
		}
	case "sendDice":
		if emoji, ok := params["emoji"]; ok && !isDiceEmoji(emoji) {
			return fmt.Errorf("Telegram sendDice emoji must be one of 🎲, 🎯, 🏀, ⚽, 🎰, or 🏈")
		}
	case "sendChatAction":
		if action, ok := params["action"]; ok && !isChatAction(action) {
			return fmt.Errorf("Telegram sendChatAction action %q is not supported", action)
		}
	case "sendVideoNote":
		if err := boundedInt(params, "length", 1, 640); err != nil {
			return err
		}
	case "setMyName":
		if err := boundedText(params, "name", 0, 64); err != nil {
			return err
		}
	case "setMyDescription":
		if err := boundedText(params, "description", 0, 512); err != nil {
			return err
		}
	case "setMyShortDescription":
		if err := boundedText(params, "short_description", 0, 120); err != nil {
			return err
		}
	case "setChatTitle":
		if err := boundedText(params, "title", 1, 128); err != nil {
			return err
		}
	case "setChatDescription":
		if err := boundedText(params, "description", 0, 255); err != nil {
			return err
		}
	case "sendLocation", "editMessageLiveLocation":
		if err := boundedFloat(params, "latitude", -90, 90); err != nil {
			return err
		}
		if err := boundedFloat(params, "longitude", -180, 180); err != nil {
			return err
		}
		if err := boundedFloat(params, "horizontal_accuracy", 0, 1500); err != nil {
			return err
		}
		if err := boundedInt(params, "live_period", 60, 86400); err != nil {
			return err
		}
	case "setMyCommands":
		if err := collectionLimit(params, "commands", 1, 100); err != nil {
			return err
		}
		if err := validateCommands(params); err != nil {
			return err
		}
	case "answerPreCheckoutQuery":
		if ok, present := params["ok"]; present && strings.EqualFold(ok, "false") && strings.TrimSpace(params["error_message"]) == "" {
			return fmt.Errorf("Telegram answerPreCheckoutQuery requires error_message when ok is false")
		}
	case "answerShippingQuery":
		if ok, present := params["ok"]; present && strings.EqualFold(ok, "false") && strings.TrimSpace(params["error_message"]) == "" {
			return fmt.Errorf("Telegram answerShippingQuery requires error_message when ok is false")
		}
	case "editMessageReplyMarkup":
		if err := validateChatOrInline(params); err != nil {
			return err
		}
	}
	for name, value := range params {
		if strings.HasPrefix(value, "file(") {
			if err := ValidateFileReference(value); err != nil {
				return fmt.Errorf("Telegram parameter %s: %w", name, err)
			}
		}
	}
	return nil
}

func collectionLimit(params map[string]string, name string, min, max int) error {
	value, ok := params[name]
	if !ok || !strings.HasPrefix(strings.TrimSpace(value), "[") {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(value), &items); err != nil {
		return fmt.Errorf("Telegram parameter %s must be a JSON array: %w", name, err)
	}
	if len(items) < min || len(items) > max {
		return fmt.Errorf("Telegram parameter %s must contain %d..%d items (got %d)", name, min, max, len(items))
	}
	return nil
}

func validateMediaGroup(params map[string]string) error {
	value, ok := params["media"]
	if !ok || !strings.HasPrefix(strings.TrimSpace(value), "[") {
		return nil
	}
	var media []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(value), &media); err != nil {
		return fmt.Errorf("Telegram parameter media must be a JSON array: %w", err)
	}
	if len(media) == 0 {
		return nil
	}
	groupType := media[0].Type
	for _, item := range media {
		if item.Type == "" {
			return fmt.Errorf("Telegram media group item type is required")
		}
		if groupType == "audio" || groupType == "document" {
			if item.Type != groupType {
				return fmt.Errorf("Telegram %s media groups cannot contain %s items", groupType, item.Type)
			}
			continue
		}
		if item.Type != "photo" && item.Type != "video" {
			return fmt.Errorf("Telegram media group type %q cannot be combined with photo/video items", item.Type)
		}
	}
	return nil
}

func boundedText(params map[string]string, name string, min, max int) error {
	value, ok := params[name]
	if !ok {
		return nil
	}
	length := utf8.RuneCountInString(value)
	if length < min || length > max {
		return fmt.Errorf("Telegram parameter %s must contain %d..%d characters", name, min, max)
	}
	return nil
}

func validateWebhook(params map[string]string) error {
	if value, ok := params["url"]; ok && value != "" {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return fmt.Errorf("Telegram setWebhook url must be a valid HTTPS URL")
		}
	}
	if value, ok := params["ip_address"]; ok && value != "" && net.ParseIP(value) == nil {
		return fmt.Errorf("Telegram setWebhook ip_address must be a valid IP address")
	}
	if err := boundedText(params, "secret_token", 1, 256); err != nil {
		return err
	}
	if value, ok := params["secret_token"]; ok {
		for _, char := range value {
			if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '_' || char == '-') {
				return fmt.Errorf("Telegram setWebhook secret_token contains an unsupported character")
			}
		}
	}
	return nil
}

func validateCommands(params map[string]string) error {
	value, ok := params["commands"]
	if !ok || !strings.HasPrefix(strings.TrimSpace(value), "[") {
		return nil
	}
	var commands []struct {
		Command     string `json:"command"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal([]byte(value), &commands); err != nil {
		return fmt.Errorf("Telegram parameter commands must be a JSON array: %w", err)
	}
	for _, command := range commands {
		if length := utf8.RuneCountInString(command.Command); length < 1 || length > 32 {
			return fmt.Errorf("Telegram command must contain 1..32 characters")
		}
		if length := utf8.RuneCountInString(command.Description); length < 1 || length > 256 {
			return fmt.Errorf("Telegram command description must contain 1..256 characters")
		}
	}
	return nil
}

func isDiceEmoji(value string) bool {
	switch value {
	case "🎲", "🎯", "🏀", "⚽", "🎰", "🏈":
		return true
	default:
		return false
	}
}

func isChatAction(value string) bool {
	switch value {
	case "typing", "upload_photo", "record_video", "upload_video", "record_voice", "upload_voice", "upload_document", "choose_sticker", "find_location", "record_video_note", "upload_video_note":
		return true
	default:
		return false
	}
}

func validateChatOrInline(params map[string]string) error {
	chat, hasChat := params["chat_id"]
	message, hasMessage := params["message_id"]
	_, hasInline := params["inline_message_id"]
	if hasInline && (hasChat || hasMessage) {
		return fmt.Errorf("Telegram parameters inline_message_id and chat_id/message_id are mutually exclusive")
	}
	if !hasInline && (!hasChat || !hasMessage || chat == "" || message == "") {
		return fmt.Errorf("Telegram method requires either inline_message_id or chat_id with message_id")
	}
	return nil
}

// ValidateFileReference validates the DSL's explicit file("...") value.
// It accepts a local path, a Telegram file_id, an HTTP(S) URL, or attach://name.
func ValidateFileReference(value string) error {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "file(") || !strings.HasSuffix(value, ")") {
		return fmt.Errorf("invalid file reference")
	}
	inner := strings.TrimSpace(value[len("file(") : len(value)-1])
	if len(inner) >= 2 && inner[0] == '"' && inner[len(inner)-1] == '"' {
		inner = inner[1 : len(inner)-1]
	}
	if inner == "" || strings.ContainsRune(inner, '\x00') {
		return fmt.Errorf("file reference is empty or contains NUL")
	}
	if strings.HasPrefix(inner, "attach://") || strings.HasPrefix(inner, "file_id:") {
		return nil
	}
	if parsed, err := url.Parse(inner); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") {
		return nil
	}
	if filepath.IsAbs(inner) {
		if _, err := os.Stat(inner); err != nil {
			return fmt.Errorf("local file %q is not readable: %w", inner, err)
		}
	}
	return nil
}

func boundedInt(params map[string]string, name string, min, max int64) error {
	value, ok := params[name]
	if !ok {
		return nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < min || n > max {
		return fmt.Errorf("Telegram parameter %s must be an integer in %d..%d", name, min, max)
	}
	return nil
}

func minimumInt(params map[string]string, name string, min int64) error {
	value, ok := params[name]
	if !ok {
		return nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < min {
		return fmt.Errorf("Telegram parameter %s must be an integer >= %d", name, min)
	}
	return nil
}

func boundedFloat(params map[string]string, name string, min, max float64) error {
	value, ok := params[name]
	if !ok {
		return nil
	}
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < min || n > max {
		return fmt.Errorf("Telegram parameter %s must be a number in %v..%v", name, min, max)
	}
	return nil
}
