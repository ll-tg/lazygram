package infra

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	lazygram "github.com/ll-tg/lazygram/gen/lazygram"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// SourceRunner keeps one compiled .lz VM alive over protobuf/gRPC with mTLS.
// Go owns lifecycle and ingress; Rust owns parsing and dispatch. Telegram JSON
// is decoded only at the external webhook boundary.
type SourceRunner struct {
	Command        string
	Source         string
	BotToken       string
	Addr           string
	Cert           string
	Key            string
	CA             string
	AllowedBlocks  []string
	MaxOutputBytes int
	MaxProcesses   int

	mu            sync.Mutex
	cmd           *exec.Cmd
	conn          *grpc.ClientConn
	client        lazygram.RuntimeBridgeClient
	runtimeSource string
	processDone   chan struct{}
}

func (r *SourceRunner) Ready() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cmd != nil && r.conn != nil && r.client != nil
}

type APIAction struct {
	Method string
	Params map[string]string
}

type ChannelSetupAction struct {
	Channel string
	Success string
	Error   string
}

func DecodeAPIAction(value string) (APIAction, bool, error) {
	if !strings.HasPrefix(value, "@api|") {
		return APIAction{}, false, nil
	}
	parts := strings.Split(value, "|")
	if len(parts) < 2 || parts[1] == "" {
		return APIAction{}, true, fmt.Errorf("invalid api action")
	}
	action := APIAction{Method: parts[1], Params: make(map[string]string)}
	for _, part := range parts[2:] {
		key, encoded, ok := strings.Cut(part, "=")
		if !ok || key == "" {
			return APIAction{}, true, fmt.Errorf("invalid api parameter")
		}
		decoded, err := hex.DecodeString(encoded)
		if err != nil {
			return APIAction{}, true, fmt.Errorf("decode api parameter %q: %w", key, err)
		}
		if _, exists := action.Params[key]; exists {
			return APIAction{}, true, fmt.Errorf("duplicate api parameter %q", key)
		}
		action.Params[key] = string(decoded)
	}
	return action, true, nil
}

func DecodeChannelSetupAction(value string) (ChannelSetupAction, bool, error) {
	if !strings.HasPrefix(value, "@channel_setup|") {
		return ChannelSetupAction{}, false, nil
	}
	parts := strings.Split(value, "|")
	if len(parts) != 4 {
		return ChannelSetupAction{}, true, fmt.Errorf("invalid channel setup action")
	}
	action := ChannelSetupAction{}
	seen := make(map[string]bool, 3)
	for _, part := range parts[1:] {
		key, encoded, ok := strings.Cut(part, "=")
		if !ok || !validChannelSetupKey(key) || seen[key] {
			return ChannelSetupAction{}, true, fmt.Errorf("invalid channel setup parameter")
		}
		decoded, err := hex.DecodeString(encoded)
		if err != nil {
			return ChannelSetupAction{}, true, fmt.Errorf("decode channel setup parameter %q: %w", key, err)
		}
		seen[key] = true
		switch key {
		case "channel":
			action.Channel = string(decoded)
		case "success":
			action.Success = string(decoded)
		case "error":
			action.Error = string(decoded)
		}
	}
	if action.Channel == "" || action.Success == "" || action.Error == "" || len(seen) != 3 {
		return ChannelSetupAction{}, true, fmt.Errorf("incomplete channel setup action")
	}
	return action, true, nil
}

func validChannelSetupKey(key string) bool {
	return key == "channel" || key == "success" || key == "error"
}

// DecodeAPIActionBatch decodes a sequence of individually hex-encoded API actions.
func DecodeAPIActionBatch(value string) ([]APIAction, bool, error) {
	if !strings.HasPrefix(value, "@batch|") {
		return nil, false, nil
	}
	parts := strings.Split(value, "|")
	if len(parts) < 3 {
		return nil, true, fmt.Errorf("invalid api action batch")
	}
	actions := make([]APIAction, 0, len(parts)-1)
	for _, encoded := range parts[1:] {
		if encoded == "" {
			return nil, true, fmt.Errorf("empty api action in batch")
		}
		decoded, err := hex.DecodeString(encoded)
		if err != nil {
			return nil, true, fmt.Errorf("decode api action batch: %w", err)
		}
		action, recognized, err := DecodeAPIAction(string(decoded))
		if err != nil || !recognized {
			if err == nil {
				err = fmt.Errorf("batch item is not an api action")
			}
			return nil, true, err
		}
		actions = append(actions, action)
	}
	return actions, true, nil
}

type telegramChat struct {
	ID int64 `json:"id"`
}

type telegramMessage struct {
	Chat telegramChat `json:"chat"`
	Text string       `json:"text"`
}

type TelegramMessage struct {
	Message               *telegramMessage `json:"message"`
	EditedMessage         *telegramMessage `json:"edited_message"`
	ChannelPost           *telegramMessage `json:"channel_post"`
	EditedChannelPost     *telegramMessage `json:"edited_channel_post"`
	BusinessMessage       *telegramMessage `json:"business_message"`
	EditedBusinessMessage *telegramMessage `json:"edited_business_message"`
	CallbackQuery         *struct {
		ID      string           `json:"id"`
		Data    string           `json:"data"`
		Message *telegramMessage `json:"message"`
	} `json:"callback_query"`
}

func decodeTelegramEvent(payload []byte) (chatID int64, text string, callbackID string, eventKind string, routeContext map[string]string, err error) {
	var update TelegramMessage
	if err := json.Unmarshal(payload, &update); err != nil {
		return 0, "", "", "", nil, err
	}
	if update.Message != nil {
		return update.Message.Chat.ID, update.Message.Text, "", "message", makeRouteContext(payload, "message", update.Message.Text, update.Message.Chat.ID, ""), nil
	}
	if update.EditedMessage != nil {
		return update.EditedMessage.Chat.ID, update.EditedMessage.Text, "", "edited_message", makeRouteContext(payload, "edited_message", update.EditedMessage.Text, update.EditedMessage.Chat.ID, ""), nil
	}
	if update.ChannelPost != nil {
		return update.ChannelPost.Chat.ID, update.ChannelPost.Text, "", "channel_post", makeRouteContext(payload, "channel_post", update.ChannelPost.Text, update.ChannelPost.Chat.ID, ""), nil
	}
	if update.EditedChannelPost != nil {
		return update.EditedChannelPost.Chat.ID, update.EditedChannelPost.Text, "", "edited_channel_post", makeRouteContext(payload, "edited_channel_post", update.EditedChannelPost.Text, update.EditedChannelPost.Chat.ID, ""), nil
	}
	if update.BusinessMessage != nil {
		return update.BusinessMessage.Chat.ID, update.BusinessMessage.Text, "", "business_message", makeRouteContext(payload, "business_message", update.BusinessMessage.Text, update.BusinessMessage.Chat.ID, ""), nil
	}
	if update.EditedBusinessMessage != nil {
		return update.EditedBusinessMessage.Chat.ID, update.EditedBusinessMessage.Text, "", "edited_business_message", makeRouteContext(payload, "edited_business_message", update.EditedBusinessMessage.Text, update.EditedBusinessMessage.Chat.ID, ""), nil
	}
	if update.CallbackQuery != nil {
		if update.CallbackQuery.Message != nil {
			return update.CallbackQuery.Message.Chat.ID, update.CallbackQuery.Data, update.CallbackQuery.ID, "callback_query", makeRouteContext(payload, "callback_query", update.CallbackQuery.Data, update.CallbackQuery.Message.Chat.ID, update.CallbackQuery.ID), nil
		}
		return 0, update.CallbackQuery.Data, update.CallbackQuery.ID, "callback_query", makeRouteContext(payload, "callback_query", update.CallbackQuery.Data, 0, update.CallbackQuery.ID), nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return 0, "", "", "", nil, err
	}
	for _, kind := range []string{
		"inline_query", "chosen_inline_result", "shipping_query", "pre_checkout_query",
		"my_chat_member", "chat_member", "chat_join_request", "poll", "poll_answer",
		"message_reaction", "message_reaction_count", "chat_boost", "removed_chat_boost",
		"business_connection", "purchased_paid_media", "deleted_business_messages",
		"guest_message", "widget_query", "shared_widget_query", "managed_bot",
		"subscription", "stopped_message_generation",
	} {
		if raw, ok := fields[kind]; ok {
			text := eventRouteText(raw)
			return 0, text, "", kind, makeRouteContext(payload, kind, text, 0, ""), nil
		}
	}
	return 0, "", "", "", nil, fmt.Errorf("telegram update has no routable event")
}

func makeRouteContext(payload []byte, kind, text string, chatID int64, callbackID string) map[string]string {
	values := make(map[string]string)
	if text != "" {
		values["text"] = text
	}
	if chatID != 0 {
		values["chat_id"] = fmt.Sprint(chatID)
	}
	if callbackID != "" {
		values["callback_query_id"] = callbackID
	}
	var update map[string]json.RawMessage
	if json.Unmarshal(payload, &update) != nil {
		return values
	}
	if id := scalarJSONText(update["update_id"]); id != "" {
		values["update_id"] = id
	}
	var event map[string]json.RawMessage
	if json.Unmarshal(update[kind], &event) != nil {
		return values
	}
	for _, key := range []string{"id", "user_id", "chat_id", "message_id", "invoice_payload", "data", "query"} {
		if value := scalarJSONText(event[key]); value != "" {
			values[key] = value
		}
	}
	if id := values["id"]; id != "" {
		values["event_id"] = id
		values[kind+"_id"] = id
	}
	for _, key := range []string{"from", "user", "chat", "message"} {
		var nested map[string]json.RawMessage
		if json.Unmarshal(event[key], &nested) != nil {
			continue
		}
		if key == "from" || key == "user" {
			if id := scalarJSONText(nested["id"]); id != "" {
				values["user_id"] = id
			}
		}
		if key == "chat" {
			if id := scalarJSONText(nested["id"]); id != "" {
				values["chat_id"] = id
			}
		}
		if key == "message" {
			if id := scalarJSONText(nested["message_id"]); id != "" {
				values["message_id"] = id
			}
			var chat map[string]json.RawMessage
			if json.Unmarshal(nested["chat"], &chat) == nil {
				if id := scalarJSONText(chat["id"]); id != "" {
					values["chat_id"] = id
				}
			}
		}
	}
	return values
}

func scalarJSONText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	if json.Unmarshal(raw, &value) == nil {
		return value
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		return number.String()
	}
	return ""
}

func eventRouteText(raw json.RawMessage) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	for _, key := range []string{"data", "query", "id", "user_id", "chat_id", "invoice_payload"} {
		value, ok := fields[key]
		if !ok {
			continue
		}
		var text string
		if json.Unmarshal(value, &text) == nil {
			return text
		}
		var number int64
		if json.Unmarshal(value, &number) == nil {
			return fmt.Sprint(number)
		}
	}
	return ""
}

func DecodeTelegramMessage(payload []byte) (chatID int64, text string, err error) {
	chatID, text, _, _, _, err = decodeTelegramEvent(payload)
	return
}

func (r *SourceRunner) Start(ctx context.Context) error {
	if r.Command == "" {
		return fmt.Errorf("source runner command is required")
	}
	if r.Source == "" {
		return fmt.Errorf(".lz source path is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd != nil {
		return fmt.Errorf("source runner already started")
	}
	if r.Addr == "" {
		return fmt.Errorf("gRPC VM address is required")
	}
	sourcePath := r.Source
	ownedSource := ""
	if r.runtimeSource != "" {
		sourcePath = r.runtimeSource
	} else {
		source, err := os.ReadFile(r.Source)
		if err != nil {
			return err
		}
		snapshot, err := os.CreateTemp("", ".lazygram-source-*")
		if err != nil {
			return err
		}
		ownedSource = snapshot.Name()
		if _, err := snapshot.Write(source); err != nil {
			_ = snapshot.Close()
			_ = os.Remove(ownedSource)
			return err
		}
		if err := snapshot.Close(); err != nil {
			_ = os.Remove(ownedSource)
			return err
		}
		sourcePath = ownedSource
	}
	keepSource := false
	defer func() {
		if ownedSource != "" && !keepSource {
			_ = os.Remove(ownedSource)
		}
	}()
	args := []string{sourcePath, "--grpc", "--quiet", "--listen", r.Addr, "--cert", r.Cert, "--key", r.Key, "--ca", r.CA}
	for _, block := range r.AllowedBlocks {
		args = append(args, "--allow-block", block)
	}
	if r.MaxOutputBytes > 0 {
		args = append(args, "--native-max-output-bytes", fmt.Sprint(r.MaxOutputBytes))
	}
	if r.MaxProcesses > 0 {
		args = append(args, "--native-max-processes", fmt.Sprint(r.MaxProcesses))
	}
	// The runner process is owned by SourceRunner and is stopped explicitly by
	// Stop. Do not bind it to a short startup/dial timeout context: callers may
	// cancel that context after startup succeeds, which would otherwise kill a
	// healthy VM immediately.
	cmd := exec.Command(r.Command, args...)
	cmd.Env = os.Environ()
	if r.BotToken != "" {
		cmd.Env = append(cmd.Env, "LAZYGRAM_BOT_TOKEN="+r.BotToken)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	started := true
	defer func() {
		if started {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	certPEM, err := os.ReadFile(r.Cert)
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	keyPEM, err := os.ReadFile(r.Key)
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	caPEM, err := os.ReadFile(r.CA)
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		_ = cmd.Process.Kill()
		return fmt.Errorf("invalid VM CA certificate")
	}
	clientCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(dialCtx, r.Addr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs: pool, Certificates: []tls.Certificate{clientCert}, ServerName: "localhost", MinVersion: tls.VersionTLS13,
	})), grpc.WithBlock())
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	r.cmd, r.conn = cmd, conn
	r.client = lazygram.NewRuntimeBridgeClient(conn)
	r.processDone = make(chan struct{})
	if ownedSource != "" {
		r.runtimeSource = ownedSource
	}
	go r.waitForProcess(cmd, r.processDone)
	started = false
	keepSource = true
	return nil
}

func (r *SourceRunner) waitForProcess(cmd *exec.Cmd, done chan struct{}) {
	_ = cmd.Wait()
	r.mu.Lock()
	if r.cmd == cmd {
		if r.conn != nil {
			_ = r.conn.Close()
		}
		r.cmd, r.conn, r.client = nil, nil, nil
		r.processDone = nil
	}
	r.mu.Unlock()
	close(done)
}

// HandleReply converts a Telegram message to a route input and returns the
// route output received over the protobuf VM bridge.
func (r *SourceRunner) HandleReply(ctx context.Context, update Update) (string, int64, string, map[string]string, error) {
	chatID, payload, callbackID, eventKind, routeContext, decodeErr := decodeTelegramEvent(update.Payload)
	if decodeErr != nil {
		payload = strings.TrimRight(string(update.Payload), "\r\n")
	}
	if strings.ContainsAny(payload, "\r\n") {
		return "", 0, "", nil, fmt.Errorf("update payload contains newline")
	}
	r.mu.Lock()
	if r.cmd == nil {
		r.mu.Unlock()
		return "", 0, "", nil, fmt.Errorf("source runner is not started")
	}
	client := r.client
	r.mu.Unlock()
	if client == nil {
		return "", 0, "", nil, fmt.Errorf("source runner gRPC client is not connected")
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	kind := "route.request"
	if eventKind != "" {
		kind = "event:" + eventKind
	}
	if strings.HasPrefix(update.Kind, "telegram.route:") {
		kind = "route:" + strings.TrimPrefix(update.Kind, "telegram.route:")
	}
	response, err := client.Execute(callCtx, &lazygram.Envelope{
		Kind:    kind,
		Payload: []byte(payload),
	})
	if err != nil {
		return "", 0, "", nil, err
	}
	return string(response.GetPayload()), chatID, callbackID, routeContext, nil
}

func (r *SourceRunner) Handle(ctx context.Context, update Update) error {
	_, _, _, _, err := r.HandleReply(ctx, update)
	return err
}

func (r *SourceRunner) Stop() error {
	r.mu.Lock()
	cmd, done, conn := r.cmd, r.processDone, r.conn
	if cmd == nil {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	_ = cmd.Process.Kill()
	if done != nil {
		<-done
	}
	r.mu.Lock()
	if r.cmd == cmd {
		r.cmd, r.conn, r.client, r.processDone = nil, nil, nil, nil
	}
	r.mu.Unlock()
	return nil
}

// Close stops the VM and removes the private source snapshot. Stop alone keeps
// the snapshot so a reload or supervised restart can restore the last-known-good
// program.
func (r *SourceRunner) Close() error {
	stopErr := r.Stop()
	r.mu.Lock()
	snapshot := r.runtimeSource
	r.runtimeSource = ""
	r.mu.Unlock()
	if snapshot != "" {
		if err := os.Remove(snapshot); err != nil && !os.IsNotExist(err) {
			if stopErr != nil {
				return fmt.Errorf("stop source runner: %v; remove source snapshot: %w", stopErr, err)
			}
			return fmt.Errorf("remove source snapshot: %w", err)
		}
	}
	return stopErr
}

// Reload writes the already-read source atomically and starts a fresh VM. The
// caller invokes this only after the hot-reloader has observed a file change.
func (r *SourceRunner) Reload(source []byte) error {
	tmp, err := os.CreateTemp("", ".lazygram-source-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	keepSource := false
	defer func() {
		if !keepSource {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(source); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	r.mu.Lock()
	previousSource := r.runtimeSource
	r.mu.Unlock()
	_ = r.Stop()
	r.mu.Lock()
	r.runtimeSource = tmpName
	r.mu.Unlock()
	if err := r.Start(context.Background()); err != nil {
		r.mu.Lock()
		r.runtimeSource = previousSource
		r.mu.Unlock()
		if restoreErr := r.Start(context.Background()); restoreErr != nil {
			return fmt.Errorf("start reloaded source: %w (restore previous source: %v)", err, restoreErr)
		}
		return fmt.Errorf("start reloaded source: %w (previous source restored)", err)
	}
	if previousSource != "" {
		_ = os.Remove(previousSource)
	}
	keepSource = true
	return nil
}
