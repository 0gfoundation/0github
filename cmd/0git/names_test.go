package main

import (
	"strings"
	"testing"
)

// Review of #70: org create refuses a site-reserved name before it opens
// a key or creates a stream at 0G, not after, at the gateway.
func TestOrgCreateRefusesReservedFirst(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_0G_GATEWAY", "http://127.0.0.1:1")
	t.Chdir(t.TempDir())
	for _, name := range []string{"install.sh", "v1", "pack"} {
		err := orgCmd([]string{"create", name})
		if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "wallet key") {
			t.Errorf("org create %s: %v", name, err)
		}
	}
	// An existing organization named before the stricter rule is still
	// named: show gets past the name, to the missing key.
	if err := orgCmd([]string{"show", "pack"}); err == nil || strings.HasPrefix(err.Error(), "usage") {
		t.Errorf("org show pack: %v", err)
	}
}
