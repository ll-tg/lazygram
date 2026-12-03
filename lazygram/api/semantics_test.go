package api

import (
	"strings"
	"testing"
)

func TestAnswerInlineQueryAllowsEmptyResultsAndCapsAtFifty(t *testing.T) {
	if err := ValidateMethodParams("answerInlineQuery", map[string]string{"results": "[]"}); err != nil {
		t.Fatalf("empty results should be accepted: %v", err)
	}
	results50 := "[" + strings.TrimSuffix(strings.Repeat(`{},`, 50), ",") + "]"
	if err := ValidateMethodParams("answerInlineQuery", map[string]string{"results": results50}); err != nil {
		t.Fatalf("50 results should be accepted: %v", err)
	}
	results51 := "[" + strings.TrimSuffix(strings.Repeat(`{},`, 51), ",") + "]"
	if err := ValidateMethodParams("answerInlineQuery", map[string]string{"results": results51}); err == nil {
		t.Fatal("expected more than 50 inline results to be rejected")
	}
}

func TestBoundedFloatRejectsNonFiniteNumbers(t *testing.T) {
	for _, value := range []string{"NaN", "+Inf", "-Inf", "91", "-91"} {
		if err := boundedFloat(map[string]string{"latitude": value}, "latitude", -90, 90); err == nil {
			t.Errorf("latitude %q should be rejected", value)
		}
	}
	if err := boundedFloat(map[string]string{"longitude": "96.1735"}, "longitude", -180, 180); err != nil {
		t.Fatalf("valid longitude rejected: %v", err)
	}
}

func TestMediaGroupRequiresTwoToTenEntries(t *testing.T) {
	for _, test := range []struct {
		name  string
		count int
		valid bool
	}{
		{name: "one", count: 1},
		{name: "two", count: 2, valid: true},
		{name: "ten", count: 10, valid: true},
		{name: "eleven", count: 11},
	} {
		t.Run(test.name, func(t *testing.T) {
			items := make([]string, test.count)
			for i := range items {
				items[i] = `{"type":"photo","media":"file_id"}`
			}
			err := ValidateMethodParams("sendMediaGroup", map[string]string{"media": "[" + strings.Join(items, ",") + "]"})
			if test.valid && err != nil {
				t.Fatalf("valid media count rejected: %v", err)
			}
			if !test.valid && err == nil {
				t.Fatal("invalid media count should be rejected")
			}
		})
	}
}

func TestMediaGroupAllowsOnlySupportedTypeMixes(t *testing.T) {
	for _, test := range []struct {
		name  string
		items string
		valid bool
	}{
		{name: "photo with video", items: `[{"type":"photo"},{"type":"video"}]`, valid: true},
		{name: "audio only", items: `[{"type":"audio"},{"type":"audio"}]`, valid: true},
		{name: "document only", items: `[{"type":"document"},{"type":"document"}]`, valid: true},
		{name: "audio with photo", items: `[{"type":"audio"},{"type":"photo"}]`},
		{name: "document with video", items: `[{"type":"document"},{"type":"video"}]`},
		{name: "unsupported type", items: `[{"type":"animation"},{"type":"animation"}]`},
		{name: "missing type", items: `[{"type":"photo"},{}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateMethodParams("sendMediaGroup", map[string]string{"media": test.items})
			if test.valid && err != nil {
				t.Fatalf("supported media group rejected: %v", err)
			}
			if !test.valid && err == nil {
				t.Fatal("unsupported media group should be rejected")
			}
		})
	}
}
