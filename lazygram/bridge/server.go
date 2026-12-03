package bridge

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	lazygram "github.com/ll-tg/lazygram/gen/lazygram"
	telegramapi "github.com/ll-tg/lazygram/lazygram/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"
)

// Executor is implemented by the Rust VM host. It receives protobuf payloads and
// returns protobuf payloads; no JSON is used across this boundary.
type Executor interface {
	Execute(context.Context, *lazygram.Envelope) (*lazygram.Envelope, error)
}

// TelegramTransport is the Go API layer exposed to the Rust runtime.
type TelegramTransport interface {
	Call(context.Context, string, []byte) ([]byte, error)
}

// TelegramMultipartTransport is optionally implemented by transports that can
// send binary attachments. Keeping this capability optional preserves support
// for lightweight test transports and non-HTTP adapters.
type TelegramMultipartTransport interface {
	CallMultipartChecked(context.Context, string, map[string]string, map[string][]byte) (telegramapi.Response, error)
}

type Server struct {
	lazygram.UnimplementedRuntimeBridgeServer
	executor Executor
	telegram TelegramTransport
	fileRoot string
	grpc     *grpc.Server
	stopOnce sync.Once
}

const maxBridgeMessageSize = 4 << 20

func NewServer(executor Executor, telegram TelegramTransport, tlsConfig *tls.Config) (*Server, error) {
	return NewServerWithFileRoot(executor, telegram, tlsConfig, "")
}

// NewServerWithFileRoot enables file(...) Telegram uploads only from fileRoot.
func NewServerWithFileRoot(executor Executor, telegram TelegramTransport, tlsConfig *tls.Config, fileRoot string) (*Server, error) {
	if executor == nil || telegram == nil {
		return nil, fmt.Errorf("executor and telegram transport are required")
	}
	if tlsConfig == nil {
		return nil, fmt.Errorf("mTLS configuration is required")
	}
	s := &Server{executor: executor, telegram: telegram, fileRoot: fileRoot}
	s.grpc = grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsConfig)),
		grpc.MaxRecvMsgSize(maxBridgeMessageSize),
		grpc.MaxSendMsgSize(maxBridgeMessageSize),
	)
	lazygram.RegisterRuntimeBridgeServer(s.grpc, s)
	return s, nil
}

func (s *Server) Execute(ctx context.Context, in *lazygram.Envelope) (*lazygram.Envelope, error) {
	if in == nil {
		return nil, fmt.Errorf("nil envelope")
	}
	return s.executor.Execute(ctx, in)
}

func (s *Server) Telegram(ctx context.Context, in *lazygram.TelegramRequest) (*lazygram.TelegramResponse, error) {
	if in == nil || in.GetMethod() == "" {
		return nil, fmt.Errorf("telegram method is required")
	}
	method := in.GetMethod()
	if !regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`).MatchString(method) {
		return nil, fmt.Errorf("invalid telegram method %q", method)
	}
	found := false
	for _, candidate := range generatedMethods {
		if candidate == method {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("unknown telegram method %q", method)
	}

	values, err := url.ParseQuery(string(in.GetParameters()))
	if err != nil {
		return nil, fmt.Errorf("decode Telegram parameters: %w", err)
	}
	form := make(map[string]string, len(values))
	files := make(map[string][]byte)
	for key, entries := range values {
		if len(entries) == 0 {
			continue
		}
		value := entries[len(entries)-1]
		if path, ok, parseErr := localFileReference(value); parseErr != nil {
			return nil, fmt.Errorf("Telegram parameter %q: %w", key, parseErr)
		} else if ok {
			content, readErr := readFileWithinRoot(s.fileRoot, path)
			if readErr != nil {
				return nil, fmt.Errorf("Telegram file %q: %w", path, readErr)
			}
			form[key] = "attach://" + key
			files[key] = content
			continue
		}
		form[key] = value
	}
	if len(files) > 0 {
		multipart, ok := s.telegram.(TelegramMultipartTransport)
		if !ok {
			return nil, fmt.Errorf("Telegram method %q requires multipart-capable transport", method)
		}
		response, callErr := multipart.CallMultipartChecked(ctx, method, form, files)
		if callErr != nil {
			return nil, callErr
		}
		return &lazygram.TelegramResponse{
			Ok:          response.OK,
			Result:      response.Result,
			Description: response.Description,
			Parameters: &lazygram.TelegramResponseParameters{
				RetryAfter:      responseParameterValue(response.Parameters, func(p *telegramapi.ResponseParameters) int64 { return p.RetryAfter }),
				MigrateToChatId: responseParameterValue(response.Parameters, func(p *telegramapi.ResponseParameters) int64 { return p.MigrateToChatID }),
			},
		}, nil
	}

	encoded := url.Values{}
	for key, value := range form {
		encoded.Set(key, value)
	}
	body, err := s.telegram.Call(ctx, method, []byte(encoded.Encode()))
	if err != nil {
		return nil, err
	}
	var response telegramapi.Response
	if json.Unmarshal(body, &response) == nil {
		return &lazygram.TelegramResponse{
			Ok:          response.OK,
			Result:      response.Result,
			Description: response.Description,
			Parameters: &lazygram.TelegramResponseParameters{
				RetryAfter:      responseParameterValue(response.Parameters, func(p *telegramapi.ResponseParameters) int64 { return p.RetryAfter }),
				MigrateToChatId: responseParameterValue(response.Parameters, func(p *telegramapi.ResponseParameters) int64 { return p.MigrateToChatID }),
			},
		}, nil
	}
	return &lazygram.TelegramResponse{Ok: true, Result: body}, nil
}

func responseParameterValue(parameters *telegramapi.ResponseParameters, value func(*telegramapi.ResponseParameters) int64) int64 {
	if parameters == nil {
		return 0
	}
	return value(parameters)
}

// localFileReference recognizes the DSL's file("path") form. Telegram-native
// file IDs, URLs, and attach:// references remain ordinary form values.
func localFileReference(value string) (string, bool, error) {
	if !strings.HasPrefix(value, "file(") || !strings.HasSuffix(value, ")") {
		return "", false, nil
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(value, "file("), ")")
	path, err := strconv.Unquote(inner)
	if err != nil {
		return "", false, fmt.Errorf("invalid file reference %q: %w", value, err)
	}
	if path == "" {
		return "", false, fmt.Errorf("file reference path is empty")
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") ||
		strings.HasPrefix(path, "attach://") || strings.HasPrefix(path, "file_id:") {
		return "", false, nil
	}
	return path, true, nil
}

const maxBridgeUploadBytes int64 = 16 << 20

func readFileWithinRoot(root, requested string) ([]byte, error) {
	if root == "" {
		return nil, fmt.Errorf("local file uploads are not enabled")
	}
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
	if !info.Mode().IsRegular() || info.Size() > maxBridgeUploadBytes {
		return nil, fmt.Errorf("upload must be a regular file no larger than 16 MiB")
	}
	return os.ReadFile(resolvedPath)
}

func (s *Server) Serve(l net.Listener) error { return s.grpc.Serve(l) }
func (s *Server) Stop()                      { s.stopOnce.Do(s.grpc.GracefulStop) }

// EnvelopeCodec provides explicit protobuf encoding for adapters that need to
// persist or queue bridge messages.
type EnvelopeCodec struct{}

func (EnvelopeCodec) Marshal(v *lazygram.Envelope) ([]byte, error) { return proto.Marshal(v) }
func (EnvelopeCodec) Unmarshal(data []byte, v *lazygram.Envelope) error {
	return proto.Unmarshal(data, v)
}
