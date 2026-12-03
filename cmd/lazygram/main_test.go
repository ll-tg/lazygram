package main

import (
	"testing"

	"github.com/ll-tg/lazygram/lazygram/api"
)

func TestExpandRouteContextEmbeddedPlaceholders(t *testing.T) {
	context := map[string]string{
		"chat_id":           "-42",
		"callback_query_id": "query-7",
		"text":              "hello",
	}
	got, err := expandRouteContext("chat={chat_id}; callback={callback_query_id}; text={text}", context)
	if err != nil {
		t.Fatal(err)
	}
	if want := "chat=-42; callback=query-7; text=hello"; got != want {
		t.Fatalf("expandRouteContext() = %q, want %q", got, want)
	}
}

func TestExpandRouteContextRequiresAvailableValues(t *testing.T) {
	if _, err := expandRouteContext("query={inline_query_id}", map[string]string{"text": "cats"}); err == nil {
		t.Fatal("expected missing inline query id error")
	}
	if _, err := expandRouteContext("unknown={missing_value}", map[string]string{}); err == nil {
		t.Fatal("expected missing placeholder error")
	}
}

func TestExpandRouteContextDoesNotReexpandInsertedText(t *testing.T) {
	context := map[string]string{
		"text":    "literal {chat_id} and {missing_value}",
		"chat_id": "-42",
	}
	got, err := expandRouteContext("quoted: {text}; chat: {chat_id}", context)
	if err != nil {
		t.Fatal(err)
	}
	if want := "quoted: literal {chat_id} and {missing_value}; chat: -42"; got != want {
		t.Fatalf("expandRouteContext() = %q, want %q", got, want)
	}
}

func TestRememberLastMessageID(t *testing.T) {
	context := map[string]string{"chat_id": "-42"}
	rememberLastMessageID(api.Response{Result: []byte(`{"message_id":731}`)}, context)
	if got := context["last_message_id"]; got != "731" {
		t.Fatalf("last_message_id = %q, want 731", got)
	}
	rememberLastMessageID(api.Response{Result: []byte(`{"ok":true}`)}, context)
	if got := context["last_message_id"]; got != "731" {
		t.Fatalf("missing message id overwrote prior value: %q", got)
	}
}
