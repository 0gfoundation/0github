package seal

import (
	"bytes"
	"crypto/rand"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func TestWrap(t *testing.T) {
	priv, _ := crypto.GenerateKey()
	other, _ := crypto.GenerateKey()
	k, _ := NewKey()
	w, err := Wrap(&priv.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unwrap(priv, w)
	if err != nil || !bytes.Equal(got, k) {
		t.Fatalf("unwrap: %v", err)
	}
	if _, err := Unwrap(other, w); err == nil {
		t.Fatal("another key unwrapped it")
	}
}

func TestValue(t *testing.T) {
	k, _ := NewKey()
	s, _ := Value(k, "r/x/ref/abc", []byte("hello"))
	if v, err := OpenValue(k, "r/x/ref/abc", s); err != nil || string(v) != "hello" {
		t.Fatalf("open: %q %v", v, err)
	}
	if _, err := OpenValue(k, "r/x/ref/other", s); err == nil {
		t.Fatal("a value moved to another key opened")
	}
}

func TestStream(t *testing.T) {
	k, _ := NewKey()
	keyOf := func(e uint32) ([]byte, error) {
		if e != 7 {
			t.Fatalf("epoch %d", e)
		}
		return k, nil
	}
	for _, n := range []int{0, 1, SegmentSize - 1, SegmentSize, SegmentSize + 1, 3*SegmentSize + 5} {
		p := make([]byte, n)
		rand.Read(p)
		var c bytes.Buffer
		if err := Encrypt(k, 7, bytes.NewReader(p), &c); err != nil {
			t.Fatal(err)
		}
		if e, err := Epoch(bytes.NewReader(c.Bytes())); err != nil || e != 7 {
			t.Fatalf("epoch: %d %v", e, err)
		}
		var out bytes.Buffer
		if err := Decrypt(keyOf, bytes.NewReader(c.Bytes()), &out); err != nil || !bytes.Equal(out.Bytes(), p) {
			t.Fatalf("size %d: %v", n, err)
		}
		// Cut at a segment boundary, or anywhere: refused.
		for _, cut := range []int{headerSize, c.Len() - 1, headerSize + SegmentSize + 16} {
			if cut >= c.Len() {
				continue
			}
			if err := Decrypt(keyOf, bytes.NewReader(c.Bytes()[:cut]), &bytes.Buffer{}); err == nil {
				t.Fatalf("size %d cut at %d: decrypted", n, cut)
			}
		}
	}
}

// #87: a tagged value names its epoch and opens with that key; an untagged
// one is not mistaken for tagged.
func TestValueTagged(t *testing.T) {
	k, _ := NewKey()
	v, err := ValueTagged(k, 7, "ad", []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	e, inner, ok := ValueEpoch(v)
	if !ok || e != 7 {
		t.Fatalf("epoch %d %v", e, ok)
	}
	if got, err := OpenValue(k, "ad", inner); err != nil || string(got) != "hello" {
		t.Fatalf("open: %q %v", got, err)
	}
	if _, err := OpenValue(k, "other", inner); err == nil {
		t.Fatal("opened under another key name")
	}
	plain, _ := Value(k, "ad", []byte("hello"))
	if _, _, ok := ValueEpoch(plain); ok {
		t.Fatal("an untagged value read as tagged")
	}
}
