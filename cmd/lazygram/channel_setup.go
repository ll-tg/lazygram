package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ll-tg/lazygram/lazygram/api"
	"github.com/ll-tg/lazygram/lazygram/infra"
)

var publicChannelReference = regexp.MustCompile(`^@[A-Za-z][A-Za-z0-9_]{4,31}$`)
var privateChannelReference = regexp.MustCompile(`^-100[0-9]{5,}$`)
var channelPostCodeFence = regexp.MustCompile("(?s)```([A-Za-z0-9_+-]*)\\n(.*?)```")
var channelPostLink = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
var channelPostStrong = regexp.MustCompile(`\*\*([^*]+)\*\*`)
var channelPostItalic = regexp.MustCompile(`__([^_]+)__`)
var channelPostStrike = regexp.MustCompile(`~~([^~]+)~~`)
var channelPostSpoiler = regexp.MustCompile(`\|\|([^|]+)\|\|`)
var channelPostUnderline = regexp.MustCompile(`_([^_]+)_`)
var channelPostInlineCode = regexp.MustCompile("`([^`]+)`")

type configuredChannel struct {
	ID                int64  `json:"id"`
	Reference         string `json:"reference"`
	Username          string `json:"username,omitempty"`
	Title             string `json:"title,omitempty"`
	BotID             int64  `json:"bot_id"`
	BotStatus         string `json:"bot_status"`
	CanPostMessages   bool   `json:"can_post_messages"`
	CanEditMessages   bool   `json:"can_edit_messages"`
	CanDeleteMessages bool   `json:"can_delete_messages"`
}

type telegramChannel struct {
	ID       int64  `json:"id"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	Username string `json:"username"`
}

type telegramBot struct {
	ID int64 `json:"id"`
}

type telegramMember struct {
	Status            string `json:"status"`
	CanPostMessages   bool   `json:"can_post_messages"`
	CanEditMessages   bool   `json:"can_edit_messages"`
	CanDeleteMessages bool   `json:"can_delete_messages"`
}

func validateChannelReference(reference string) error {
	if publicChannelReference.MatchString(reference) || privateChannelReference.MatchString(reference) {
		return nil
	}
	return fmt.Errorf("channel must be a public @username or a private -100... channel ID")
}

func setupChannel(ctx context.Context, client *api.Client, source string, action infra.ChannelSetupAction) error {
	if err := validateChannelReference(action.Channel); err != nil {
		return err
	}

	chatResponse, err := client.CallFormChecked(ctx, "getChat", map[string]string{"chat_id": action.Channel})
	if err != nil {
		return err
	}
	var chat telegramChannel
	if err := json.Unmarshal(chatResponse.Result, &chat); err != nil {
		return fmt.Errorf("decode getChat result: %w", err)
	}
	if chat.ID == 0 || chat.Type != "channel" {
		return fmt.Errorf("the reference does not identify a Telegram channel")
	}

	meResponse, err := client.CallFormChecked(ctx, "getMe", nil)
	if err != nil {
		return err
	}
	var bot telegramBot
	if err := json.Unmarshal(meResponse.Result, &bot); err != nil {
		return fmt.Errorf("decode getMe result: %w", err)
	}
	if bot.ID == 0 {
		return fmt.Errorf("Telegram returned an invalid bot identity")
	}

	memberResponse, err := client.CallFormChecked(ctx, "getChatMember", map[string]string{
		"chat_id": fmt.Sprint(chat.ID),
		"user_id": fmt.Sprint(bot.ID),
	})
	if err != nil {
		return fmt.Errorf("bot is not a member of the channel: %w", err)
	}
	var member telegramMember
	if err := json.Unmarshal(memberResponse.Result, &member); err != nil {
		return fmt.Errorf("decode getChatMember result: %w", err)
	}
	if member.Status != "administrator" && member.Status != "creator" {
		return fmt.Errorf("bot must be an administrator of the channel")
	}
	if member.Status == "administrator" && !member.CanPostMessages {
		return fmt.Errorf("bot administrator permission can_post_messages is required")
	}
	if err := saveConfiguredChannel(source, configuredChannel{
		ID: chat.ID, Reference: action.Channel, Username: chat.Username, Title: chat.Title,
		BotID: bot.ID, BotStatus: member.Status, CanPostMessages: member.Status == "creator" || member.CanPostMessages,
		CanEditMessages: member.CanEditMessages, CanDeleteMessages: member.CanDeleteMessages,
	}); err != nil {
		return err
	}
	return nil
}

func saveConfiguredChannel(source string, channel configuredChannel) error {
	path, err := configuredChannelPath(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create channel state directory: %w", err)
	}
	data, err := json.MarshalIndent(channel, "", "  ")
	if err != nil {
		return fmt.Errorf("encode channel state: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".channel-config-*.tmp")
	if err != nil {
		return fmt.Errorf("create channel state temporary file: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return fmt.Errorf("protect channel state: %w", err)
	}
	if _, err := temporary.Write(append(data, '\n')); err != nil {
		temporary.Close()
		return fmt.Errorf("write channel state: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("sync channel state: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close channel state: %w", err)
	}
	if err := os.Rename(temporaryName, path); err != nil {
		return fmt.Errorf("save channel state: %w", err)
	}
	return nil
}

func loadConfiguredChannel(source string) (configuredChannel, error) {
	path, err := configuredChannelPath(source)
	if err != nil {
		return configuredChannel{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return configuredChannel{}, err
	}
	var channel configuredChannel
	if err := json.Unmarshal(data, &channel); err != nil {
		return configuredChannel{}, fmt.Errorf("decode configured channel: %w", err)
	}
	if channel.ID == 0 || !channel.CanPostMessages {
		return configuredChannel{}, fmt.Errorf("configured channel is missing or does not allow posting")
	}
	return channel, nil
}

func convertChannelPostMarkup(text string) string {
	lines := strings.Split(text, "\n")
	converted := make([]string, 0, len(lines))
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		if line == "<<" {
			block := make([]string, 0)
			index++
			for ; index < len(lines) && lines[index] != ">>" && lines[index] != "/>>"; index++ {
				block = append(block, lines[index])
			}
			if index < len(lines) {
				tag := "blockquote"
				if lines[index] == "/>>" && len(block) >= 5 {
					tag = "blockquote expandable"
				}
				converted = append(converted, "<"+tag+">"+strings.Join(block, "\n")+"</blockquote>")
				continue
			}
			converted = append(converted, "<<"+strings.Join(block, "\n"))
			continue
		}
		if strings.HasPrefix(line, "<<") && strings.HasSuffix(line, ">>") {
			converted = append(converted, "<blockquote>"+line[2:len(line)-2]+"</blockquote>")
			continue
		}
		converted = append(converted, line)
	}
	text = strings.Join(converted, "\n")
	text = channelPostCodeFence.ReplaceAllStringFunc(text, func(value string) string {
		parts := channelPostCodeFence.FindStringSubmatch(value)
		if parts[1] == "" {
			return "<pre>" + parts[2] + "</pre>"
		}
		return `<pre><code class="language-` + parts[1] + `">` + parts[2] + "</code></pre>"
	})
	text = channelPostLink.ReplaceAllString(text, `<a href="$2">$1</a>`)
	text = channelPostStrong.ReplaceAllString(text, `<b>$1</b>`)
	text = channelPostItalic.ReplaceAllString(text, `<i>$1</i>`)
	text = channelPostStrike.ReplaceAllString(text, `<s>$1</s>`)
	text = channelPostSpoiler.ReplaceAllString(text, `<tg-spoiler>$1</tg-spoiler>`)
	text = channelPostUnderline.ReplaceAllString(text, `<u>$1</u>`)
	return channelPostInlineCode.ReplaceAllString(text, `<code>$1</code>`)
}

func configuredChannelPath(source string) (string, error) {
	if source == "" {
		return "", fmt.Errorf("source path is required for channel state")
	}
	absolute, err := filepath.Abs(source)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(absolute))
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config directory: %w", err)
	}
	return filepath.Join(configDir, "lazygram", "channels", hex.EncodeToString(sum[:8])+".json"), nil
}

func channelSetupReply(action infra.ChannelSetupAction, setupErr error) string {
	if setupErr == nil {
		return action.Success
	}
	message := strings.TrimSpace(action.Error)
	if message == "" {
		message = "Channel setup failed."
	}
	return message + "\n\n" + setupErr.Error()
}
