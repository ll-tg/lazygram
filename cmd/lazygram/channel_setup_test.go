package main

import (
	"strings"
	"testing"

	"github.com/ll-tg/lazygram/lazygram/infra"
)

func TestValidateChannelReference(t *testing.T) {
	for _, reference := range []string{"@mychannel", "@channel_123", "-1001234567890"} {
		if err := validateChannelReference(reference); err != nil {
			t.Errorf("validateChannelReference(%q) = %v", reference, err)
		}
	}
	for _, reference := range []string{"mychannel", "@no", "-123456", "-100abc", "@channel-name"} {
		if err := validateChannelReference(reference); err == nil {
			t.Errorf("validateChannelReference(%q) unexpectedly succeeded", reference)
		}
	}
}

func TestChannelSetupReply(t *testing.T) {
	action := infra.ChannelSetupAction{Success: "configured", Error: "failed"}
	if got := channelSetupReply(action, nil); got != "configured" {
		t.Fatalf("success reply = %q", got)
	}
	got := channelSetupReply(action, errTestChannelSetup)
	if !strings.Contains(got, "failed") || !strings.Contains(got, "permission denied") {
		t.Fatalf("error reply = %q", got)
	}
}

var errTestChannelSetup = testError("permission denied")

type testError string

func (e testError) Error() string { return string(e) }
