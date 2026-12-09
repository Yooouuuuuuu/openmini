package agy

import (
	"strings"
	"testing"
)

func TestResultTextExhausted(t *testing.T) {
	// agy's status for the service's 429, as it printed it (Dec 2026)
	got := resultText("ERROR", "RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota).", "")
	if !strings.Contains(got, "refused this prompt") || strings.Contains(got, "check quota") {
		t.Errorf("exhausted status not explained: %q", got)
	}
	if got := resultText("ERROR", "something else", ""); got != "[openmini/agy] status ERROR: something else" {
		t.Errorf("other errors keep agy's own text: %q", got)
	}
	if got := resultText("SUCCESS", "", "hello"); got != "hello" {
		t.Errorf("success = %q", got)
	}
}
