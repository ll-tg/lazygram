package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	lazygram "github.com/ll-tg/lazygram/gen/lazygram"
	"github.com/ll-tg/lazygram/lazygram/api"
	"github.com/ll-tg/lazygram/lazygram/bridge"
	"github.com/ll-tg/lazygram/lazygram/config"
	"github.com/ll-tg/lazygram/lazygram/infra"
	"github.com/ll-tg/lazygram/lazygram/security"
)

type executor struct{}

func (executor) Execute(_ context.Context, in *lazygram.Envelope) (*lazygram.Envelope, error) {
	if in == nil {
		return nil, fmt.Errorf("nil envelope")
	}
	return &lazygram.Envelope{Id: in.GetId(), Kind: "executed:" + in.GetKind(), Payload: in.GetPayload(), TraceId: in.GetTraceId()}, nil
}

type telegramAdapter struct{ client *api.Client }

const maxUploadBytes int64 = 16 << 20

var routePlaceholderPattern = regexp.MustCompile(`\{([a-z][a-z0-9_]*)\}`)

func expandRouteContext(value string, routeContext map[string]string) (string, error) {
	var expansionErr error
	expanded := routePlaceholderPattern.ReplaceAllStringFunc(value, func(placeholder string) string {
		key := placeholder[1 : len(placeholder)-1]
		replacement, available := routeContext[key]
		if !available {
			expansionErr = fmt.Errorf("placeholder {%s} is unavailable for this update", key)
			return placeholder
		}
		return replacement
	})
	if expansionErr != nil {
		return "", expansionErr
	}
	return expanded, nil
}

func readUploadFile(root, requested string) ([]byte, error) {
	if filepath.IsAbs(requested) {
		return nil, fmt.Errorf("absolute upload paths are not allowed")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, filepath.Clean(requested))
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("upload path escapes source directory")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	rel, err = filepath.Rel(resolvedRoot, resolvedPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("upload symlink escapes source directory")
	}
	info, err := os.Stat(resolvedPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxUploadBytes {
		return nil, fmt.Errorf("upload must be a regular file no larger than 16 MiB")
	}
	return os.ReadFile(resolvedPath)
}

func (t telegramAdapter) Call(ctx context.Context, method string, payload []byte) ([]byte, error) {
	return t.client.Call(ctx, method, payload)
}

func executeTelegramAction(ctx context.Context, client *api.Client, sourceRoot string, chatID int64, routeContext map[string]string, action infra.APIAction) (api.Response, error) {
	for key, value := range action.Params {
		expanded, err := expandRouteContext(value, routeContext)
		if err != nil {
			return api.Response{}, err
		}
		action.Params[key] = expanded
	}
	if action.Method == "sendMessage" && routeContext["configured_channel_id"] != "" &&
		action.Params["chat_id"] == routeContext["configured_channel_id"] {
		action.Params["text"] = convertChannelPostMarkup(action.Params["text"])
	}
	if chatID != 0 {
		if _, exists := action.Params["chat_id"]; !exists {
			action.Params["chat_id"] = fmt.Sprint(chatID)
		}
	}
	files := make(map[string][]byte)
	for key, value := range action.Params {
		if strings.HasPrefix(value, "file(") && strings.HasSuffix(value, ")") {
			path := value[5 : len(value)-1]
			if strings.HasPrefix(path, "\"") {
				decoded, err := strconv.Unquote(path)
				if err != nil {
					return api.Response{}, fmt.Errorf("invalid file path: %w", err)
				}
				path = decoded
			}
			content, err := readUploadFile(sourceRoot, path)
			if err != nil {
				return api.Response{}, err
			}
			files[key] = content
			delete(action.Params, key)
		}
	}
	if len(files) > 0 {
		return client.CallMultipartChecked(ctx, action.Method, action.Params, files)
	}
	return client.CallFormChecked(ctx, action.Method, action.Params)
}

func rememberLastMessageID(response api.Response, routeContext map[string]string) {
	var sent struct {
		MessageID int64 `json:"message_id"`
	}
	if json.Unmarshal(response.Result, &sent) == nil && sent.MessageID > 0 {
		routeContext["last_message_id"] = fmt.Sprint(sent.MessageID)
	}
}

func loadTLS(certFile, keyFile, caFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	caBytes, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		return nil, fmt.Errorf("invalid CA certificate")
	}
	return security.MTLSConfig(pool, cert)
}

func main() {
	configFile := flag.String("config", "", "TOML runtime configuration")
	grpcAddr := flag.String("grpc", "", "mTLS gRPC listen address")
	webhookAddr := flag.String("webhook", "", "webhook listen address")
	source := flag.String("source", "", "path to the .lz bot source")
	runnerCommand := flag.String("runner", "lazygram", "lazygram Rust runner executable")
	runnerAddr := flag.String("runner-grpc", "", "Rust VM mTLS gRPC address")
	token := flag.String("token", os.Getenv("TELEGRAM_BOT_TOKEN"), "Telegram bot token")
	certFile := flag.String("cert", "", "server/client certificate PEM")
	keyFile := flag.String("key", "", "private key PEM")
	caFile := flag.String("ca", "", "trusted CA PEM")
	secret := flag.String("secret", os.Getenv("TELEGRAM_WEBHOOK_SECRET"), "Telegram webhook secret")
	flag.Parse()
	var fileConfig config.Config
	if *configFile != "" {
		var err error
		fileConfig, err = config.Load(*configFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "load config:", err)
			os.Exit(2)
		}
		if *source == "" {
			*source = fileConfig.Source
		}
		if *runnerAddr == "" {
			*runnerAddr = fileConfig.RunnerGRPC
		}
		if *webhookAddr == "" {
			*webhookAddr = fileConfig.Listen
		}
		if *token == "" {
			*token = fileConfig.API.Token
		}
		if *secret == "" {
			*secret = fileConfig.Security.WebhookSecret
		}
		if *certFile == "" {
			*certFile = fileConfig.Security.Cert
		}
		if *keyFile == "" {
			*keyFile = fileConfig.Security.Key
		}
		if *caFile == "" {
			*caFile = fileConfig.Security.CA
		}
	}
	if *grpcAddr == "" {
		*grpcAddr = "127.0.0.1:9090"
	}
	if *webhookAddr == "" {
		*webhookAddr = "127.0.0.1:8080"
	}
	if *runnerAddr == "" {
		*runnerAddr = "127.0.0.1:9091"
	}
	if *token == "" {
		fmt.Fprintln(os.Stderr, "Telegram bot token is required")
		os.Exit(2)
	}
	if *secret == "" {
		fmt.Fprintln(os.Stderr, "Telegram webhook secret is required")
		os.Exit(2)
	}
	if *certFile == "" || *keyFile == "" || *caFile == "" {
		fmt.Fprintln(os.Stderr, "-cert, -key, and -ca are required for mTLS")
		os.Exit(2)
	}
	tlsConfig, err := loadTLS(*certFile, *keyFile, *caFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	webhookTLS := tlsConfig.Clone()
	webhookTLS.ClientAuth = tls.NoClientCert
	webhookTLS.ClientCAs = nil
	if fileConfig.Security.TLSAutoReload {
		interval := time.Duration(fileConfig.Security.TLSReloadSeconds) * time.Second
		if interval <= 0 {
			interval = 30 * time.Second
		}
		webhookTLS, err = infra.ReloadingTLSConfig(*certFile, *keyFile, webhookTLS, interval)
		if err != nil {
			fmt.Fprintln(os.Stderr, "configure TLS auto-reload:", err)
			os.Exit(2)
		}
	}
	telegramClient := api.New(*token)
	metrics := infra.NewMetrics()
	telegramClient.OnCall = func(_ string, callErr error, _ time.Duration) {
		metrics.TelegramRequests.Add(1)
		if callErr != nil {
			metrics.TelegramErrors.Add(1)
		}
	}
	queueCapacity := fileConfig.QueueCapacity
	if queueCapacity <= 0 {
		queueCapacity = 1024
	}
	workerCount := fileConfig.Workers
	if workerCount <= 0 {
		workerCount = 4
	}
	queue := &infra.Queue{Capacity: queueCapacity, SpoolPath: fileConfig.QueueSpoolPath}
	if err := queue.Open(); err != nil {
		fmt.Fprintln(os.Stderr, "open durable update queue:", err)
		os.Exit(2)
	}
	var sharedCoordinator *infra.SharedQueueCoordinator
	if len(fileConfig.Cluster.Members) > 1 && fileConfig.Cluster.QueueDir != "" {
		sharedCoordinator = &infra.SharedQueueCoordinator{NodeID: fileConfig.Cluster.NodeID, Members: fileConfig.Cluster.Members, QueueDir: fileConfig.Cluster.QueueDir, Local: queue}
	}
	var luaPolicy *security.LuaPolicyManager
	if fileConfig.Security.LuaPolicyPath != "" {
		luaPolicy = security.NewLuaPolicyManager()
		if err := luaPolicy.ReloadFile(context.Background(), fileConfig.Security.LuaPolicyPath); err != nil {
			fmt.Fprintln(os.Stderr, "load Lua policy:", err)
			os.Exit(2)
		}
	}
	var poller *infra.Poller
	var sourceRunner *infra.SourceRunnerPool
	var progressStore *actionProgressStore
	webhook := &infra.Webhook{
		Queue:         queue,
		Secret:        *secret,
		Path:          fileConfig.API.WebhookPath,
		Dedup:         &infra.UpdateDeduplicator{Window: 10 * time.Minute},
		Metrics:       metrics,
		MetricsPath:   fileConfig.Runtime.MetricsPath,
		Coordinator:   sharedCoordinator,
		Policy:        luaPolicy,
		RejectUpdates: fileConfig.API.Mode == "polling",
		ReadyCheck: func() bool {
			return (poller == nil || poller.Ready()) && (sourceRunner == nil || sourceRunner.Ready())
		},
	}
	handler := infra.Handler(func(context.Context, infra.Update) error { return nil })
	if *source != "" {
		allowedBlocks := make([]string, 0, len(fileConfig.Security.Permissions))
		for block, allowed := range fileConfig.Security.Permissions {
			if allowed {
				allowedBlocks = append(allowedBlocks, block)
			}
		}
		sort.Strings(allowedBlocks)
		sourceRunner = &infra.SourceRunnerPool{
			Command: *runnerCommand, Source: *source, BotToken: *token, Addr: *runnerAddr,
			Cert: *certFile, Key: *keyFile, CA: *caFile,
			AllowedBlocks:  allowedBlocks,
			MaxOutputBytes: fileConfig.Runtime.NativeMaxOutputBytes,
			MaxProcesses:   fileConfig.Runtime.NativeMaxProcesses,
			Count:          infra.DefaultSourceRunnerCount,
			StartTimeout:   15 * time.Second,
			RestartBase:    time.Second,
			RestartMax:     30 * time.Second,
		}
		if err := sourceRunner.Start(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, "start .lz runner pool:", err)
			os.Exit(2)
		}
		progressPath, err := actionProgressPath(*source, fileConfig.QueueSpoolPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "configure Telegram action progress:", err)
			os.Exit(2)
		}
		progressStore = &actionProgressStore{path: progressPath}
		handler = func(ctx context.Context, update infra.Update) error {
			reply, chatID, callbackID, routeContext, err := sourceRunner.HandleReply(ctx, update)
			if err != nil {
				return err
			}
			if channel, channelErr := loadConfiguredChannel(*source); channelErr == nil {
				routeContext["configured_channel_id"] = fmt.Sprint(channel.ID)
			}
			if reply == "" {
				if callbackID == "" {
					return nil
				}
				_, err := telegramClient.CallFormChecked(ctx, "answerCallbackQuery", map[string]string{
					"callback_query_id": callbackID,
				})
				return err
			}
			if setupAction, recognized, decodeErr := infra.DecodeChannelSetupAction(reply); recognized {
				if decodeErr != nil {
					return decodeErr
				}
				setupErr := setupChannel(ctx, telegramClient, *source, setupAction)
				if chatID == 0 {
					return setupErr
				}
				_, sendErr := telegramClient.CallFormChecked(ctx, "sendMessage", map[string]string{
					"chat_id": fmt.Sprint(chatID),
					"text":    channelSetupReply(setupAction, setupErr),
				})
				if sendErr != nil {
					return sendErr
				}
				return nil
			}
			if actions, recognized, decodeErr := infra.DecodeAPIActionBatch(reply); recognized {
				if decodeErr != nil {
					return decodeErr
				}
				acknowledge := callbackID != ""
				for _, action := range actions {
					if action.Method == "answerCallbackQuery" {
						acknowledge = false
					}
				}
				if acknowledge {
					actions = append(actions, infra.APIAction{
						Method: "answerCallbackQuery",
						Params: map[string]string{"callback_query_id": callbackID},
					})
				}
				fingerprint, err := actionBatchFingerprint(actions, chatID, callbackID, routeContext)
				if err != nil {
					return err
				}
				return progressStore.Run(ctx, update.ID, fingerprint, actions, routeContext,
					func(ctx context.Context, action infra.APIAction, routeContext map[string]string) (api.Response, error) {
						return executeTelegramAction(ctx, telegramClient, filepath.Dir(*source), chatID, routeContext, action)
					})
			}
			if action, recognized, decodeErr := infra.DecodeAPIAction(reply); recognized {
				if decodeErr != nil {
					return decodeErr
				}
				_, err = executeTelegramAction(ctx, telegramClient, filepath.Dir(*source), chatID, routeContext, action)
				if callbackID != "" && action.Method != "answerCallbackQuery" {
					_, ackErr := telegramClient.CallFormChecked(ctx, "answerCallbackQuery", map[string]string{"callback_query_id": callbackID})
					if err == nil {
						err = ackErr
					}
				}
				return err
			}
			reply, err = expandRouteContext(reply, routeContext)
			if err != nil {
				return err
			}
			if chatID == 0 {
				if callbackID != "" {
					_, ackErr := telegramClient.CallFormChecked(ctx, "answerCallbackQuery", map[string]string{"callback_query_id": callbackID})
					return ackErr
				}
				return nil
			}
			_, err = telegramClient.CallFormChecked(ctx, "sendMessage", map[string]string{
				"chat_id": fmt.Sprint(chatID),
				"text":    reply,
			})
			return err
		}
	}
	retryBase := time.Duration(fileConfig.Runtime.RetryBaseSeconds) * time.Second
	deadLetters := &infra.DeadLetterQueue{Path: fileConfig.Runtime.DeadLetterPath, MaxBytes: fileConfig.Runtime.DeadLetterMaxBytes}
	pool := &infra.WorkerPool{
		Queue: queue, Workers: workerCount, Handler: handler,
		MaxRetries: fileConfig.Runtime.MaxRetries, RetryBase: retryBase, DeadLetters: deadLetters,
		OnAck: func(update infra.Update) error {
			if progressStore == nil {
				return nil
			}
			return progressStore.Ack(update.ID)
		},
	}
	runtime := &infra.Runtime{Queue: queue, Workers: pool, Scheduler: &infra.Scheduler{}}
	if sourceRunner != nil {
		runtime.Reload = &infra.HotReloader{Path: *source, Every: time.Second, Reload: sourceRunner.Reload}
	}
	if luaPolicy != nil {
		runtime.Reloads = append(runtime.Reloads, &infra.HotReloader{Path: fileConfig.Security.LuaPolicyPath, Every: time.Second, Reload: func(source []byte) error { return luaPolicy.Reload(context.Background(), source) }})
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := runtime.Start(ctx); err != nil {
		panic(err)
	}
	if sharedCoordinator != nil {
		go sharedCoordinator.Run(ctx.Done())
	}
	if fileConfig.API.Mode == "polling" {
		var coordinator *infra.LeaseCoordinator
		if len(fileConfig.Cluster.Members) > 1 && fileConfig.Cluster.LeasePath != "" {
			coordinator = &infra.LeaseCoordinator{NodeID: fileConfig.Cluster.NodeID, LeasePath: fileConfig.Cluster.LeasePath, TTL: time.Duration(fileConfig.Cluster.LeaseSeconds) * time.Second}
		}
		poller = &infra.Poller{Config: infra.PollerConfig{Client: telegramClient, Queue: queue, Offset: infra.OffsetStore{Path: fileConfig.API.OffsetPath}, Limit: fileConfig.API.PollingLimit, Timeout: time.Duration(fileConfig.API.PollingTimeout) * time.Second, Metrics: metrics, Coordinator: coordinator, ClearWebhook: true, Policy: luaPolicy}}
		if err := poller.Start(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "start polling:", err)
			runtime.Stop()
			os.Exit(2)
		}
	}
	grpcListener, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		panic(err)
	}
	fileRoot := ""
	if *source != "" {
		fileRoot = filepath.Dir(*source)
	}
	grpcServer, err := bridge.NewServerWithFileRoot(executor{}, telegramAdapter{telegramClient}, tlsConfig, fileRoot)
	if err != nil {
		panic(err)
	}
	go func() {
		if err := grpcServer.Serve(grpcListener); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	go func() {
		if err := webhook.ListenAndServe(*webhookAddr, webhookTLS); err != nil && err.Error() != "http: Server closed" {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	<-ctx.Done()
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	grpcServer.Stop()
	_ = webhook.Shutdown(shutdown)
	if poller != nil {
		poller.Stop()
	}
	runtime.Stop()
	if sourceRunner != nil {
		_ = sourceRunner.Stop()
	}
	if luaPolicy != nil {
		luaPolicy.Close()
	}
}
