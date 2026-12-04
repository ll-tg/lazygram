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

func TestConvertChannelPostMarkup(t *testing.T) {
	input := "**bold** __italic__ ~~strike~~ ||spoiler|| _underline_ `code`\n" +
		"```python\nprint(\"Hello\")\n```\n" +
		"[link](https://example.com)\n<<single>>\n<<\n1\n2\n3\n4\n5\n/>>"
	got := convertChannelPostMarkup(input)
	for _, want := range []string{
		"<b>bold</b>", "<i>italic</i>", "<s>strike</s>",
		"<tg-spoiler>spoiler</tg-spoiler>", "<u>underline</u>",
		"<code>code</code>", `<pre><code class="language-python">`,
		`<a href="https://example.com">link</a>`,
		"<blockquote>single</blockquote>", "<blockquote expandable>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("converted post missing %q in %q", want, got)
		}
	}
	shortExpandable := convertChannelPostMarkup("<<\n1\n2\n/>>")
	if strings.Contains(shortExpandable, "expandable") {
		t.Fatalf("short quote unexpectedly became expandable: %q", shortExpandable)
	}
}

var errTestChannelSetup = testError("permission denied")

type testError string

func (e testError) Error() string { return string(e) }
