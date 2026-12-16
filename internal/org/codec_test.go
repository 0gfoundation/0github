package org

import (
	"testing"

	"github.com/0gfoundation/0github/internal/seal"
)

// #87: the epoch codec seals under the newest epoch, tagged, and opens
// values of any epoch it holds, tagged or not (sealed before tags); a
// ref's names under every epoch come newest first.
func TestEpochCodec(t *testing.T) {
	c1, _ := seal.NewKey()
	c2, _ := seal.NewKey()
	ring := NewKeyring(map[uint32][]byte{1: c1, 2: c2})
	rr := RepoRec{ID: "r1", Visibility: Private, Epoch: 1}
	codec, err := ring.EpochCodec(rr)
	if err != nil || codec.Epoch() != 2 {
		t.Fatalf("%v %v", codec, err)
	}
	k1, _ := ring.RepoKey(1, "r1")
	k2, _ := ring.RepoKey(2, "r1")
	old, _ := seal.Value(k1, "r/r1/acl", []byte("old"))
	got, err := codec.Open("r/r1/acl", old)
	if err != nil || string(got) != "old" || codec.Current("r/r1/acl", old) {
		t.Fatalf("an untagged epoch-1 value: %q %v", got, err)
	}
	cur, _ := seal.Value(k2, "r/r1/acl", []byte("cur"))
	if !codec.Current("r/r1/acl", cur) {
		t.Fatal("an untagged value under the current key is not current")
	}
	tagged, _ := codec.Seal("r/r1/acl", []byte("new"))
	if e, _, ok := seal.ValueEpoch(tagged); !ok || e != 2 {
		t.Fatalf("sealed under epoch %d (tagged %v)", e, ok)
	}
	if got, err := codec.Open("r/r1/acl", tagged); err != nil || string(got) != "new" || !codec.Current("r/r1/acl", tagged) {
		t.Fatalf("a tagged value: %q %v", got, err)
	}
	if _, err := codec.Open("r/r1/other", tagged); err == nil {
		t.Fatal("a value opened under another key name")
	}
	names := codec.Names("refs/heads/main")
	if len(names) != 2 || names[0] != codec.Name("refs/heads/main") || names[1] != seal.Name(k1, "refs/heads/main") {
		t.Fatalf("names: %v", names)
	}
}
