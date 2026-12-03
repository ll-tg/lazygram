package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Client is a generated-schema-compatible Telegram Bot API transport. JSON is
// used only at Telegram's external HTTP boundary; internal messages are proto.
type Client struct {
	Token   string
	HTTP    *http.Client
	BaseURL string
	Rate    RateLimiter
	modeMu  sync.Mutex
	mode    updateMode
	OnCall  func(method string, err error, duration time.Duration)
}

type updateMode uint8

const (
	updateModeUnset updateMode = iota
	updateModePolling
	updateModeWebhook
)

type Response struct {
	OK          bool                `json:"ok"`
	Result      json.RawMessage     `json:"result"`
	ErrorCode   int                 `json:"error_code"`
	Description string              `json:"description"`
	Parameters  *ResponseParameters `json:"parameters,omitempty"`
}

type ResponseParameters struct {
	RetryAfter      int64 `json:"retry_after,omitempty"`
	MigrateToChatID int64 `json:"migrate_to_chat_id,omitempty"`
}
type RateLimiter struct {
	mu       sync.Mutex
	Interval time.Duration
	last     time.Time
}

func validMethod(method string) bool {
	if method == "" {
		return false
	}
	for index, char := range method {
		if (char >= 'A' && char <= 'Z') || (char >= 'a' && char <= 'z') ||
			(index > 0 && char >= '0' && char <= '9') || (index > 0 && char == '_') {
			continue
		}
		return false
	}
	return true
}

func New(token string) *Client {
	return &Client{Token: token, HTTP: &http.Client{Timeout: 30 * time.Second}, BaseURL: "https://api.telegram.org", Rate: RateLimiter{Interval: time.Second / 30}}
}
func (c *Client) Call(ctx context.Context, method string, body []byte) ([]byte, error) {
	return c.callBody(ctx, method, http.MethodPost, "application/x-www-form-urlencoded", "", bytes.NewReader(body))
}

func (c *Client) callBody(ctx context.Context, method, httpMethod, contentType, query string, body io.Reader) (result []byte, err error) {
	method = NormalizeTelegramMethod(method)
	started := time.Now()
	defer func() {
		if c.OnCall != nil {
			c.OnCall(method, err, time.Since(started))
		}
	}()
	if c.Token == "" {
		return nil, fmt.Errorf("telegram token is empty")
	}
	if !validMethod(method) {
		return nil, fmt.Errorf("invalid Telegram method %q", method)
	}
	c.Rate.Wait()
	target := c.BaseURL + "/bot" + c.Token + "/" + method
	if query != "" {
		target += "?" + query
	}
	req, e := http.NewRequestWithContext(ctx, httpMethod, target, body)
	if e != nil {
		return nil, redactTokenError(e, c.Token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	res, e := httpClient.Do(req)
	if e != nil {
		return nil, redactTokenError(e, c.Token)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("telegram status %s", res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 8<<20))
}

func redactTokenError(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	message := strings.ReplaceAll(err.Error(), token, "[REDACTED]")
	if message == err.Error() {
		return err
	}
	return fmt.Errorf("%s", message)
}

// CallJSON sends a Telegram method using application/json, which is supported
// by the Bot API in addition to form-encoded requests.
func (c *Client) CallJSON(ctx context.Context, method string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode Telegram %s JSON: %w", method, err)
	}
	return c.callBody(ctx, method, http.MethodPost, "application/json", "", bytes.NewReader(body))
}

// CallGET sends a Telegram method as a query-parameter GET request.
func (c *Client) CallGET(ctx context.Context, method string, params map[string]string) ([]byte, error) {
	values := url.Values{}
	for key, value := range params {
		values.Set(key, value)
	}
	return c.callBody(ctx, method, http.MethodGet, "", values.Encode(), nil)
}

func decodeChecked(method string, body []byte) (Response, error) {
	var response Response
	if err := json.Unmarshal(body, &response); err != nil {
		return Response{}, fmt.Errorf("telegram %s response: %w", method, err)
	}
	if !response.OK {
		return response, fmt.Errorf("telegram %s: %s (%d)", method, response.Description, response.ErrorCode)
	}
	return response, nil
}

func (c *Client) CallJSONChecked(ctx context.Context, method string, payload any) (Response, error) {
	method = NormalizeTelegramMethod(method)
	params, err := jsonObjectParams(payload)
	if err != nil {
		return Response{}, fmt.Errorf("Telegram %s JSON parameters: %w", method, err)
	}
	if err := ValidateMethodParams(method, params); err != nil {
		return Response{}, err
	}
	if err := c.validateUpdateMode(method); err != nil {
		return Response{}, err
	}
	body, err := c.CallJSON(ctx, method, payload)
	if err != nil {
		return Response{}, err
	}
	response, err := decodeChecked(method, body)
	if err == nil {
		c.recordUpdateMode(method)
	}
	return response, err
}

func (c *Client) CallGETChecked(ctx context.Context, method string, params map[string]string) (Response, error) {
	method = NormalizeTelegramMethod(method)
	if err := ValidateMethodParams(method, params); err != nil {
		return Response{}, err
	}
	if err := c.validateUpdateMode(method); err != nil {
		return Response{}, err
	}
	body, err := c.CallGET(ctx, method, params)
	if err != nil {
		return Response{}, err
	}
	response, err := decodeChecked(method, body)
	if err == nil {
		c.recordUpdateMode(method)
	}
	return response, err
}

// CallForm is the convenient public API for Telegram method parameters.
func (c *Client) CallForm(ctx context.Context, method string, params map[string]string) ([]byte, error) {
	values := url.Values{}
	for key, value := range params {
		values.Set(key, value)
	}
	return c.Call(ctx, method, []byte(values.Encode()))
}

func (c *Client) CallFormChecked(ctx context.Context, method string, params map[string]string) (Response, error) {
	method = NormalizeTelegramMethod(method)
	if err := ValidateMethodParams(method, params); err != nil {
		return Response{}, err
	}
	if err := c.validateUpdateMode(method); err != nil {
		return Response{}, err
	}
	body, err := c.CallForm(ctx, method, params)
	if err != nil {
		return Response{}, err
	}
	response, err := decodeChecked(method, body)
	if err == nil {
		c.recordUpdateMode(method)
	}
	return response, err
}

func validateMultipartSizes(method string, files map[string][]byte) error {
	limit := int64(50 << 20)
	if method == "sendPhoto" {
		limit = 10 << 20
	}
	for name, content := range files {
		if int64(len(content)) > limit {
			return fmt.Errorf("Telegram %s attachment %q exceeds the %d MB multipart limit", method, name, limit/(1<<20))
		}
	}
	return nil
}

func (c *Client) validateUpdateMode(method string) error {
	c.modeMu.Lock()
	defer c.modeMu.Unlock()
	if method == "getUpdates" && c.mode == updateModeWebhook {
		return fmt.Errorf("Telegram getUpdates cannot be used while a webhook is active; call deleteWebhook first")
	}
	if method == "setWebhook" && c.mode == updateModePolling {
		return fmt.Errorf("Telegram setWebhook cannot be used after polling on this client; call deleteWebhook or create a new client")
	}
	return nil
}

func (c *Client) recordUpdateMode(method string) {
	c.modeMu.Lock()
	defer c.modeMu.Unlock()
	switch method {
	case "getUpdates":
		c.mode = updateModePolling
	case "setWebhook":
		c.mode = updateModeWebhook
	case "deleteWebhook":
		c.mode = updateModeUnset
	}
}

// ResetUpdateMode clears only lazygram's local source-mode observation. It does
// not call Telegram and should be used after an externally managed transition.
func (c *Client) ResetUpdateMode() {
	c.modeMu.Lock()
	c.mode = updateModeUnset
	c.modeMu.Unlock()
}

func (c *Client) CallMultipartChecked(ctx context.Context, method string, params map[string]string, files map[string][]byte) (Response, error) {
	method = NormalizeTelegramMethod(method)
	if c.Token == "" {
		return Response{}, fmt.Errorf("telegram token is empty")
	}
	if !validMethod(method) {
		return Response{}, fmt.Errorf("invalid Telegram method %q", method)
	}
	if err := ValidateMethodParams(method, params); err != nil {
		return Response{}, err
	}
	if err := validateMultipartSizes(method, files); err != nil {
		return Response{}, err
	}
	if err := c.validateUpdateMode(method); err != nil {
		return Response{}, err
	}
	c.Rate.Wait()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, value := range params {
		if err := writer.WriteField(key, value); err != nil {
			return Response{}, err
		}
	}
	for name, content := range files {
		part, err := writer.CreateFormFile(name, filepath.Base(name))
		if err != nil {
			return Response{}, err
		}
		if _, err := part.Write(content); err != nil {
			return Response{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return Response{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/bot"+c.Token+"/"+method, &body)
	if err != nil {
		return Response{}, redactTokenError(err, c.Token)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return Response{}, redactTokenError(err, c.Token)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return Response{}, fmt.Errorf("telegram status %s", res.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return Response{}, err
	}
	var response Response
	if err := json.Unmarshal(raw, &response); err != nil {
		return Response{}, fmt.Errorf("telegram %s response: %w", method, err)
	}
	if !response.OK {
		return response, fmt.Errorf("telegram %s: %s (%d)", method, response.Description, response.ErrorCode)
	}
	c.recordUpdateMode(method)
	return response, nil
}

func DecodeResult[T any](response Response) (T, error) {
	var result T
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return result, fmt.Errorf("decode Telegram result: %w", err)
	}
	return result, nil
}

func (r *RateLimiter) Wait() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Interval <= 0 {
		return
	}
	now := time.Now()
	if !r.last.IsZero() {
		if d := r.Interval - now.Sub(r.last); d > 0 {
			time.Sleep(d)
		}
	}
	r.last = time.Now()
}
