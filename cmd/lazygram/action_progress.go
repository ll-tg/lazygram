package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/ll-tg/lazygram/lazygram/api"
	"github.com/ll-tg/lazygram/lazygram/infra"
)

const (
	actionProgressVersion       = 1
	maxActionProgressUpdates    = 4096
	maxProgressFingerprintBytes = 64
	maxProgressMessageIDBytes   = 32
)

type actionProgressStore struct {
	path string
}

type actionProgressFile struct {
	Version int                       `json:"version"`
	Updates map[string]actionProgress `json:"updates"`
}

type actionProgress struct {
	Fingerprint   string `json:"fingerprint"`
	NextAction    int    `json:"next_action"`
	LastMessageID string `json:"last_message_id,omitempty"`
	Complete      bool   `json:"complete,omitempty"`
}

// actionProgressPath places durable progress next to the configured queue spool
// when available, otherwise under the user's persistent config directory. The
// source hash keeps multiple bots sharing one state directory from sharing records.
func actionProgressPath(sourcePath, queueSpoolPath string) (string, error) {
	absSource, err := filepath.Abs(sourcePath)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(absSource)
	if queueSpoolPath != "" {
		spool, err := filepath.Abs(queueSpoolPath)
		if err != nil {
			return "", err
		}
		dir = filepath.Dir(spool)
	} else {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("find persistent user config directory: %w", err)
		}
		dir = filepath.Join(configDir, "lazygram", "action-progress")
	}
	sum := sha256.Sum256([]byte(absSource))
	return filepath.Join(dir, "lazygramd-action-progress-"+hex.EncodeToString(sum[:8])+".json"), nil
}

func actionBatchFingerprint(actions []infra.APIAction, chatID int64, callbackID string, routeContext map[string]string) (string, error) {
	value := struct {
		Actions      []infra.APIAction `json:"actions"`
		ChatID       int64             `json:"chat_id"`
		CallbackID   string            `json:"callback_id"`
		RouteContext map[string]string `json:"route_context"`
	}{actions, chatID, callbackID, routeContext}
	data, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode Telegram action batch fingerprint: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// Run resumes a batch only when its identity matches the batch previously
// checkpointed for this Telegram update. It holds an OS file lock across the
// network calls so concurrent workers or daemon processes cannot execute the
// same update's actions in parallel.
func (s actionProgressStore) Run(
	ctx context.Context,
	updateID int64,
	fingerprint string,
	actions []infra.APIAction,
	routeContext map[string]string,
	execute func(context.Context, infra.APIAction, map[string]string) (api.Response, error),
) error {
	if updateID <= 0 {
		return fmt.Errorf("invalid update id %d for Telegram action progress", updateID)
	}
	if s.path == "" {
		return fmt.Errorf("Telegram action progress path is empty")
	}
	if len(fingerprint) != maxProgressFingerprintBytes {
		return fmt.Errorf("invalid Telegram action batch fingerprint length %d", len(fingerprint))
	}
	if len(actions) == 0 {
		return nil
	}
	if routeContext == nil {
		routeContext = make(map[string]string)
	}
	if len(routeContext["last_message_id"]) > maxProgressMessageIDBytes {
		return fmt.Errorf("last_message_id is too large to checkpoint")
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return fmt.Errorf("create Telegram action progress directory: %w", err)
	}
	lock, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open Telegram action progress lock: %w", err)
	}
	defer lock.Close()
	if err := flockContext(ctx, lock); err != nil {
		return fmt.Errorf("lock Telegram action progress: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	state, err := s.load()
	if err != nil {
		return err
	}
	key := strconv.FormatInt(updateID, 10)
	progress, exists := state.Updates[key]
	if exists && progress.Fingerprint != fingerprint {
		return fmt.Errorf("Telegram action batch fingerprint changed for update %d; refusing to repeat or skip actions", updateID)
	}
	if exists && progress.Complete {
		// Handler success may have preceded a crash before the durable queue ACK.
		// Keep the marker so redelivery skips already-executed API actions.
		return nil
	}
	if !exists {
		if len(state.Updates) >= maxActionProgressUpdates {
			return fmt.Errorf("Telegram action progress capacity (%d updates) is exhausted; refusing to execute a new batch", maxActionProgressUpdates)
		}
		progress = actionProgress{Fingerprint: fingerprint}
		state.Updates[key] = progress
		if err := s.save(state); err != nil {
			return err
		}
	}
	if progress.NextAction < 0 || progress.NextAction > len(actions) {
		return fmt.Errorf("invalid saved action index %d for update %d with %d actions", progress.NextAction, updateID, len(actions))
	}
	if progress.LastMessageID != "" {
		routeContext["last_message_id"] = progress.LastMessageID
	}

	for index := progress.NextAction; index < len(actions); index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		response, err := execute(ctx, actions[index], routeContext)
		if err != nil {
			return err
		}
		rememberLastMessageID(response, routeContext)
		if len(routeContext["last_message_id"]) > maxProgressMessageIDBytes {
			return fmt.Errorf("last_message_id is too large to checkpoint")
		}
		progress.NextAction = index + 1
		progress.LastMessageID = routeContext["last_message_id"]
		progress.Complete = progress.NextAction == len(actions)
		state.Updates[key] = progress
		if err := s.save(state); err != nil {
			return err
		}
	}

	// Keep completion durable until WorkerPool confirms Queue.Ack. A crash in
	// that gap can then redeliver the update without repeating API actions.
	return nil
}

// Ack removes progress only after the queue update has been durably
// acknowledged. This also releases partial progress when an update is
// permanently dead-lettered after retries.
func (s actionProgressStore) Ack(updateID int64) error {
	if updateID <= 0 {
		return fmt.Errorf("invalid update id %d for Telegram action progress ACK", updateID)
	}
	if s.path == "" {
		return fmt.Errorf("Telegram action progress path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return fmt.Errorf("create Telegram action progress directory: %w", err)
	}
	lock, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open Telegram action progress lock: %w", err)
	}
	defer lock.Close()
	if err := flockContext(context.Background(), lock); err != nil {
		return fmt.Errorf("lock Telegram action progress: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	state, err := s.load()
	if err != nil {
		return err
	}
	key := strconv.FormatInt(updateID, 10)
	if _, exists := state.Updates[key]; !exists {
		return nil
	}
	delete(state.Updates, key)
	return s.save(state)
}

func flockContext(ctx context.Context, file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (s actionProgressStore) load() (actionProgressFile, error) {
	state := actionProgressFile{Version: actionProgressVersion, Updates: make(map[string]actionProgress)}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return actionProgressFile{}, fmt.Errorf("read Telegram action progress: %w", err)
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return actionProgressFile{}, fmt.Errorf("decode Telegram action progress: %w", err)
	}
	if state.Version != actionProgressVersion || state.Updates == nil {
		return actionProgressFile{}, fmt.Errorf("unsupported or invalid Telegram action progress file version %d", state.Version)
	}
	if len(state.Updates) > maxActionProgressUpdates {
		return actionProgressFile{}, fmt.Errorf("Telegram action progress contains more than %d updates", maxActionProgressUpdates)
	}
	return state, nil
}

func (s actionProgressStore) save(state actionProgressFile) error {
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode Telegram action progress: %w", err)
	}
	dir := filepath.Dir(s.path)
	temporary, err := os.CreateTemp(dir, ".lazygramd-action-progress-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary Telegram action progress file: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0600); err != nil {
		temporary.Close()
		return fmt.Errorf("set Telegram action progress permissions: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return fmt.Errorf("write Telegram action progress: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("sync Telegram action progress: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close Telegram action progress: %w", err)
	}
	if err := os.Rename(temporaryPath, s.path); err != nil {
		return fmt.Errorf("replace Telegram action progress: %w", err)
	}
	directory, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open Telegram action progress directory: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync Telegram action progress directory: %w", err)
	}
	return nil
}
