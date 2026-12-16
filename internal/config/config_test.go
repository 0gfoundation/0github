package config

import "testing"

// Review of #57: a 0g:// URL is parsed for its syntax alone, so a
// gateway's repository under a namespace named before the stricter rule
// (pack/newrepo), or named so (alice/pack), parses; direct mode, whose
// keys such a segment would garble, refuses it with DirectName.
func TestParseURLSyntaxOnly(t *testing.T) {
	for _, u := range []string{"0g://pack/newrepo", "0g://alice/pack", "0g://alice/app.git", "0g://alice/app/"} {
		if _, err := ParseURL(u); err != nil {
			t.Errorf("ParseURL(%q): %v", u, err)
		}
	}
	for _, u := range []string{"0g://alice/..", "0g://", "https://x/y", "0g://a b/c"} {
		if _, err := ParseURL(u); err == nil {
			t.Errorf("ParseURL(%q) accepted", u)
		}
	}
	if err := DirectName("pack/newrepo"); err == nil {
		t.Error("direct mode took pack/newrepo")
	}
	if err := DirectName("alice/app"); err != nil {
		t.Errorf("direct mode refused alice/app: %v", err)
	}
}
