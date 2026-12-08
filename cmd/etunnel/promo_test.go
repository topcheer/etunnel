package main

import (
	"strings"
	"testing"
)

// The sign-off under the URL line points at both repositories and is two
// lines plus the one blank line the banner always ended with.
func TestPromoLines(t *testing.T) {
	got := promoLines()
	for _, want := range []string{
		"https://github.com/topcheer/etunnel",
		"https://github.com/topcheer/ggcode",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("promoLines() lacks %s: %q", want, got)
		}
	}
	if !strings.HasSuffix(got, "\n\n") || strings.Contains(strings.TrimSuffix(got, "\n"), "\n\n") {
		t.Errorf("promoLines() must be two lines and one blank line: %q", got)
	}
}
