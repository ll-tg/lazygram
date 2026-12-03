package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckedJSONValidationMatchesFormAndGET(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		params  map[string]string
		payload map[string]any
	}{
		{
			name:   "bounded text",
			method: "sendMessage",
			params: map[string]string{"text": strings.Repeat("x", 4097)},
			payload: map[string]any{
				"text": strings.Repeat("x", 4097),
			},
		},
		{
			name:   "nested media array",
			method: "sendMediaGroup",
			params: map[string]string{"media": `[{"type":"audio"},{"type":"photo"}]`},
			payload: map[string]any{
				"media": []any{map[string]any{"type": "audio"}, map[string]any{"type": "photo"}},
			},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
			}))
			defer server.Close()
			client := &Client{Token: "test-token", HTTP: server.Client(), BaseURL: server.URL}

			_, formErr := client.CallFormChecked(context.Background(), test.method, test.params)
			_, getErr := client.CallGETChecked(context.Background(), test.method, test.params)
			_, jsonErr := client.CallJSONChecked(context.Background(), test.method, test.payload)
			if formErr == nil || getErr == nil || jsonErr == nil {
				t.Fatalf("expected all checked call forms to reject invalid parameters; form=%v get=%v json=%v", formErr, getErr, jsonErr)
			}
			if formErr.Error() != getErr.Error() || formErr.Error() != jsonErr.Error() {
				t.Fatalf("validation errors differ: form=%q get=%q json=%q", formErr, getErr, jsonErr)
			}
			if calls != 0 {
				t.Fatalf("invalid parameters reached HTTP server %d times", calls)
			}
		})
	}
}

func TestCheckedJSONSupportsValidObjectPayload(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer server.Close()
	client := &Client{Token: "test-token", HTTP: server.Client(), BaseURL: server.URL}

	_, err := client.CallJSONChecked(context.Background(), "sendMessage", map[string]any{"text": "hello"})
	if err != nil {
		t.Fatalf("valid JSON object rejected: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected one HTTP request, got %d", calls)
	}
}

func TestCheckedJSONRejectsNonObjectPayload(t *testing.T) {
	client := &Client{Token: "test-token"}
	if _, err := client.CallJSONChecked(context.Background(), "sendMessage", []string{"hello"}); err == nil {
		t.Fatal("expected a non-object JSON payload to be rejected")
	}
}
