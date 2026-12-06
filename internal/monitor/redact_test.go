package monitor

import (
	"strings"
	"testing"
)

func TestRedactArgsAuthAndURL(t *testing.T) {
	got := RedactArgs([]string{"curl", "-H", "Authorization: Bearer abcdefghijklmnop", "https://user:hunter2@example.com/x", "plain"})
	for _, leak := range []string{"abcdefghijklmnop", "hunter2"} {
		if strings.Contains(got, leak) {
			t.Errorf("secret %q leaked: %s", leak, got)
		}
	}
	if !strings.Contains(got, "example.com/x") || !strings.Contains(got, "plain") {
		t.Errorf("over-redacted: %s", got)
	}
}

func TestRedactArgsTruncatesOnRuneBoundary(t *testing.T) {
	got := RedactArgs([]string{strings.Repeat("é", 3000)})
	if !strings.HasSuffix(got, "…") || strings.ContainsRune(got, '�') {
		t.Errorf("bad truncation")
	}
}
