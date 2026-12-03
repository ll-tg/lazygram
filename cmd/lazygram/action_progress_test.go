package main

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ll-tg/lazygram/lazygram/api"
	"github.com/ll-tg/lazygram/lazygram/infra"
)

func TestActionProgressResumesAfterLaterActionFailsAndStoreRestart(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "progress.json")
	actions := []infra.APIAction{
		{Method: "sendMessage", Params: map[string]string{"text": "first"}},
		{Method: "sendMessage", Params: map[string]string{"text": "second {last_message_id}"}},
	}
	baseContext := map[string]string{"chat_id": "42"}
	fingerprint, err := actionBatchFingerprint(actions, 42, "", baseContext)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	secondActionLastMessageID := ""
	execute := func(_ context.Context, action infra.APIAction, routeContext map[string]string) (api.Response, error) {
		calls[action.Params["text"]]++
		if action.Params["text"] == "first" {
			return api.Response{Result: []byte(`{"message_id":731}`)}, nil
		}
		secondActionLastMessageID = routeContext["last_message_id"]
		if calls[action.Params["text"]] == 1 {
			return api.Response{}, errors.New("explicit Telegram API failure")
		}
		return api.Response{}, nil
	}

	firstContext := map[string]string{"chat_id": "42"}
	if err := (actionProgressStore{path: storePath}).Run(context.Background(), 99, fingerprint, actions, firstContext, execute); err == nil {
		t.Fatal("first run succeeded; expected action two to fail")
	}
	if calls["first"] != 1 || calls["second {last_message_id}"] != 1 {
		t.Fatalf("first run call counts = %#v, want one call to each action", calls)
	}

	// A newly constructed store models a process restart; progress must come
	// from the atomically written file rather than memory in the first store.
	restartedStore := actionProgressStore{path: storePath}
	retryContext := map[string]string{"chat_id": "42"}
	if err := restartedStore.Run(context.Background(), 99, fingerprint, actions, retryContext, execute); err != nil {
		t.Fatalf("retry after store restart: %v", err)
	}
	if calls["first"] != 1 {
		t.Fatalf("first action was repeated after retry: call count %d", calls["first"])
	}
	if calls["second {last_message_id}"] != 2 {
		t.Fatalf("second action call count = %d, want 2", calls["second {last_message_id}"])
	}
	if secondActionLastMessageID != "731" {
		t.Fatalf("restored last_message_id = %q, want 731", secondActionLastMessageID)
	}
	state, err := restartedStore.load()
	if err != nil {
		t.Fatal(err)
	}
	if progress, ok := state.Updates["99"]; !ok || !progress.Complete {
		t.Fatalf("completed batch marker was not retained before queue ACK: %#v", progress)
	}
	completedCalls := calls["second {last_message_id}"]
	if err := restartedStore.Run(context.Background(), 99, fingerprint, actions, map[string]string{"chat_id": "42"}, execute); err != nil {
		t.Fatalf("redelivery before queue ACK: %v", err)
	}
	if calls["second {last_message_id}"] != completedCalls {
		t.Fatal("redelivery before queue ACK repeated a completed API action")
	}
	if err := restartedStore.Ack(99); err != nil {
		t.Fatalf("cleanup after queue ACK: %v", err)
	}
	state, err = restartedStore.load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Updates["99"]; ok {
		t.Fatal("completed progress marker remained after queue ACK cleanup")
	}
}

func TestActionProgressPathDoesNotDependOnSourceDirectory(t *testing.T) {
	sourceDir := t.TempDir()
	path, err := actionProgressPath(filepath.Join(sourceDir, "bot.lz"), "")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) == sourceDir {
		t.Fatalf("checkpoint path %q is inside source directory %q", path, sourceDir)
	}
}

func TestActionProgressRejectsChangedBatchForPartiallyCompletedUpdate(t *testing.T) {
	store := actionProgressStore{path: filepath.Join(t.TempDir(), "progress.json")}
	original := []infra.APIAction{{Method: "sendMessage", Params: map[string]string{"text": "original"}}}
	fingerprint, err := actionBatchFingerprint(original, 1, "", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	fail := func(context.Context, infra.APIAction, map[string]string) (api.Response, error) {
		calls++
		return api.Response{}, errors.New("API failure")
	}
	if err := store.Run(context.Background(), 100, fingerprint, original, map[string]string{}, fail); err == nil {
		t.Fatal("first run succeeded; expected API failure")
	}
	changed := []infra.APIAction{{Method: "sendMessage", Params: map[string]string{"text": "changed"}}}
	changedFingerprint, err := actionBatchFingerprint(changed, 1, "", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Run(context.Background(), 100, changedFingerprint, changed, map[string]string{}, fail); err == nil {
		t.Fatal("changed action batch was accepted for a partially completed update")
	}
	if calls != 1 {
		t.Fatalf("execute called %d times after fingerprint mismatch; want only initial attempt", calls)
	}
}

func TestActionProgressCapacityFailsClosedBeforeExecutingNewBatch(t *testing.T) {
	store := actionProgressStore{path: filepath.Join(t.TempDir(), "progress.json")}
	actions := []infra.APIAction{{Method: "sendMessage", Params: map[string]string{"text": "new"}}}
	fingerprint, err := actionBatchFingerprint(actions, 1, "", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	updates := make(map[string]actionProgress, maxActionProgressUpdates)
	for index := 0; index < maxActionProgressUpdates; index++ {
		updates[strconv.Itoa(index+1)] = actionProgress{Fingerprint: fingerprint}
	}
	if err := store.save(actionProgressFile{Version: actionProgressVersion, Updates: updates}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	execute := func(context.Context, infra.APIAction, map[string]string) (api.Response, error) {
		calls++
		return api.Response{}, nil
	}
	if err := store.Run(context.Background(), int64(maxActionProgressUpdates+1), fingerprint, actions, map[string]string{}, execute); err == nil {
		t.Fatal("new batch was accepted after progress capacity was exhausted")
	}
	if calls != 0 {
		t.Fatalf("API execute called %d times after capacity exhaustion; want 0", calls)
	}
}

func TestActionProgressAckRemovesPartialDeadLetteredBatch(t *testing.T) {
	store := actionProgressStore{path: filepath.Join(t.TempDir(), "progress.json")}
	actions := []infra.APIAction{{Method: "sendMessage", Params: map[string]string{"text": "retry"}}}
	fingerprint, err := actionBatchFingerprint(actions, 1, "", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Run(context.Background(), 101, fingerprint, actions, map[string]string{}, func(context.Context, infra.APIAction, map[string]string) (api.Response, error) {
		return api.Response{}, errors.New("permanent API failure")
	}); err == nil {
		t.Fatal("Run() succeeded; expected API failure")
	}
	state, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	if progress, ok := state.Updates["101"]; !ok || progress.Complete {
		t.Fatalf("expected partial checkpoint before dead-letter ACK, got %#v", progress)
	}
	if err := store.Ack(101); err != nil {
		t.Fatalf("cleanup after durable dead-letter ACK: %v", err)
	}
	state, err = store.load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Updates["101"]; ok {
		t.Fatal("partial checkpoint remained after durable dead-letter ACK")
	}
}
