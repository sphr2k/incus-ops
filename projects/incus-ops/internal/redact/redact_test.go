package redact

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

const sentinel = "fixture-secret-sentinel"

func TestTextRemovesSecretMaterial(t *testing.T) {
	for _, input := range []string{
		"read -----BEGIN PRIVATE KEY-----\n" + sentinel + "\n-----END PRIVATE KEY----- failed",
		"truncated -----BEGIN CERTIFICATE-----\n" + sentinel,
		"clone https://user:" + sentinel + "@git.example.test/repo.git",
		"Authorization: Bearer " + sentinel,
		"token=" + sentinel + " rejected",
		`client_secret: "` + sentinel + ` with space"`,
		"DOPPLER_TOKEN=" + sentinel,
	} {
		if got := Text(input); strings.Contains(got, sentinel) || !strings.Contains(got, "REDACTED") {
			t.Fatalf("Text(%q) = %q", input, got)
		}
	}
	plain := "management identity changes from 38dbf108 to 779f82b6"
	if got := Text(plain); got != plain {
		t.Fatalf("Text changed plain text: %q", got)
	}
}

func TestDetailIsBoundedSingleLine(t *testing.T) {
	if Detail(nil) != "" {
		t.Fatal("nil error has a detail")
	}
	got := Detail(errors.New("first\nsecond\t\x00third  " + strings.Repeat("ä", MaxDetail)))
	if strings.ContainsAny(got, "\n\t\x00") || !strings.HasPrefix(got, "first second third ") {
		t.Fatalf("detail is not a single line: %q", got)
	}
	if len(got) > MaxDetail || !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Fatalf("detail is not bounded valid UTF-8: %d %q", len(got), got)
	}
}
