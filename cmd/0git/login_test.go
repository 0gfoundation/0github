package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Issue #19, follow-up: when a login's outcome is unknown, the message
// keeps the key file. Absence from the Push keys page proves nothing: that
// page lists linked keys only, and the key may be registered regardless.
func TestUnknownOutcomeKeepsTheKey(t *testing.T) {
	msg := unknownOutcome(errors.New("the gateway did not answer"), "0xABC", "/k/new-abc.key", "https://git.example.org", "alice").Error()
	for _, want := range []string{"keep that file", "zerog.alice.keyFile /k/new-abc.key", "https://git.example.org/-/keys", "revoked or never registered"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "else delete the file") {
		t.Errorf("message still says to delete the key when 0github does not list it:\n%s", msg)
	}
}

// Issue #58: login -dir keys stores an absolute path, which git config
// readers find from any folder.
func TestKeyDirAbsolute(t *testing.T) {
	wd, _ := os.Getwd()
	got, err := keyDir("keys")
	if err != nil || got != filepath.Join(wd, "keys") {
		t.Fatalf("keyDir(keys) = %q %v", got, err)
	}
	if got, err := keyDir(""); err != nil || !filepath.IsAbs(got) || !strings.HasSuffix(got, filepath.Join("0github", "keys")) {
		t.Fatalf("default: %q %v", got, err)
	}
}
