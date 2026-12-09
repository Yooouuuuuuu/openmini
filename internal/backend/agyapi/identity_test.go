package agyapi

import (
	"strings"
	"testing"
	"testing/iotest"

	"openmini/internal/backend"
)

func TestScanBuild(t *testing.T) {
	data := "junk google_src/files/ none here ... googlefile:/google_src/files/1036773067/depot/google3 more"
	// one byte per read: the marker and the number arrive split across reads
	if got := scanBuild(iotest.OneByteReader(strings.NewReader(data))); got != "1036773067" {
		t.Errorf("scanBuild = %q, want 1036773067", got)
	}
	if got := scanBuild(strings.NewReader(data)); got != "1036773067" {
		t.Errorf("scanBuild (one read) = %q", got)
	}
	if got := scanBuild(strings.NewReader("no build here")); got != "" {
		t.Errorf("scanBuild without a marker = %q, want empty", got)
	}
}

func TestOutdatedReplyMatchesService(t *testing.T) {
	// the text the service sends in place of an answer (Dec 2026)
	got := "This version of Antigravity is no longer supported. Please download and install the latest version at https://antigravity.google/download to continue using the agent and unlock our latest models, including Gemini 4 Argon on eligible plans."
	if !strings.HasPrefix(got, outdatedReply) {
		t.Error("outdatedReply no longer matches the service's refusal")
	}
}

func TestExhaustedNote(t *testing.T) {
	n := backend.ExhaustedNote("")
	if strings.Contains(n, "retry after") || !strings.Contains(n, "quota is used up") || !strings.Contains(n, "refused this prompt") {
		t.Errorf("note without Retry-After = %q", n)
	}
	if n := backend.ExhaustedNote("30"); !strings.HasSuffix(n, "retry after 30") {
		t.Errorf("note with Retry-After = %q", n)
	}
}
