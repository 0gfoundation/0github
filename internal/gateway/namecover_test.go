package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// stagedKeys hides the content key wraps under key (a prefix) from the
// first hideScans reads of an organization's keys, runs onScan before the
// read numbered at (from 1), runs afterRepos after the first read of
// repository records, and counts the records read.
type stagedKeys struct {
	store.Streams
	key        string
	hideScans  int32
	at         int32
	onScan     func()
	afterRepos func()
	crypt      atomic.Int32
	repoRows   atomic.Int32
}

func (s *stagedKeys) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	n := int32(0)
	if string(prefix) == "crypt/" {
		n = s.crypt.Add(1)
		if n == s.at && s.onScan != nil {
			s.onScan()
		}
	}
	kvs, err := s.Streams.Scan(ctx, id, prefix)
	if err != nil {
		return kvs, err
	}
	if string(prefix) == "repo/" {
		if s.repoRows.Add(int32(len(kvs))) == int32(len(kvs)) && s.afterRepos != nil {
			s.afterRepos()
		}
	}
	if n == 0 || (s.hideScans >= 0 && n > s.hideScans) {
		return kvs, nil
	}
	out := kvs[:0:0]
	for _, kv := range kvs {
		if !strings.HasPrefix(string(kv.Key), s.key) {
			out = append(out, kv)
		}
	}
	return out, nil
}

// #116 follow-up: a lookup missing the earlier key does not accept its miss
// when the state changes after its search. Read 1 of the keys is the
// search's keyring, read 2 the key-state check.
func TestNameMissCoverageRaces(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hideScans int32 // -1: always
		reseal    bool  // re-seal the repository before read 2
		rotate    bool  // rotate to epoch 3 and re-seal after the name epochs are read
		allWraps  bool  // hide every epoch 1 wrap, as after unlinking keys
		want      int   // 200 found, 500 provisioning error
		epoch     uint32
	}{
		{name: "re-seal after the search", hideScans: -1, reseal: true, want: http.StatusOK, epoch: 2},
		{name: "wrap visible after the search", hideScans: 1, want: http.StatusInternalServerError},
		{name: "no change", hideScans: -1, want: http.StatusInternalServerError},
		{name: "second rotation after the name epochs", hideScans: -1, reseal: true, rotate: true, want: http.StatusOK, epoch: 3},
		{name: "every epoch 1 wrap gone", hideScans: -1, allWraps: true, want: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			ctx := context.Background()
			removedFromBigRepo(t, r)
			tg, err := r.gw.resolve(ctx, "alice", "app")
			if err != nil {
				t.Fatal(err)
			}
			if tg.rr.Epoch != 1 || tg.epoch != 2 {
				t.Fatalf("record epoch %d, current %d: want 1 and 2", tg.rr.Epoch, tg.epoch)
			}
			if tc.rotate {
				r.join("member") // to be removed again: a second rotation
			}
			hidden := "crypt/1/" + repo.Addr(r.gw.address())
			if tc.allWraps {
				hidden = "crypt/1/"
			}
			hook := &stagedKeys{Streams: r.s, key: hidden, hideScans: tc.hideScans, at: 2}
			if tc.rotate {
				hook.afterRepos = func() {
					if err := r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none"); err != nil {
						t.Errorf("second removal: %v", err)
						return
					}
					tg2, err := r.gw.resolve(ctx, "alice", "app")
					if err != nil {
						t.Errorf("resolve after the second removal: %v", err)
						return
					}
					if err := r.gw.rewrite(ctx, tg2); err != nil {
						t.Errorf("second re-seal: %v", err)
					}
				}
			}
			if tc.reseal {
				hook.onScan = func() {
					if err := r.gw.rewrite(ctx, tg); err != nil {
						t.Errorf("re-seal: %v", err)
					}
				}
			}
			other := &Server{Streams: hook, Registry: r.gw.Registry, Key: r.gw.Key, noBackground: true}
			got, err := other.resolve(ctx, "alice", "app")
			switch {
			case errors.Is(err, repo.ErrNoRepo):
				t.Fatalf("a miss without the epoch 1 key was taken as authoritative: %v", err)
			case tc.want == http.StatusOK && (err != nil || got.rr.Epoch != tc.epoch):
				t.Fatalf("want the re-sealed repository, got %+v %v", got, err)
			case tc.want != http.StatusOK && (statusOf(err) != tc.want || !strings.Contains(err.Error(), "key provisioning")):
				t.Fatalf("want a provisioning error, got %v", err)
			}
		})
	}
}

// A miss on a gateway holding every content key reads no repository
// records: the coverage check needs none.
func TestProvisionedMissReadsNoRecords(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for _, vis := range []string{org.Public, org.Private} {
		name := "r" + vis
		if err := r.gw.doCreateRepo(ctx, caller{User: addrOf(r.aliceK)}, "alice", name, vis); err != nil {
			t.Fatal(err)
		}
	}
	hook := &stagedKeys{Streams: r.s, hideScans: 0}
	other := &Server{Streams: hook, Registry: r.gw.Registry, Key: r.gw.Key, noBackground: true}
	if _, err := other.resolve(ctx, "alice", "nosuch"); !errors.Is(err, repo.ErrNoRepo) || statusOf(err) != http.StatusNotFound {
		t.Fatalf("provisioned miss: %v", err)
	}
	if n := hook.repoRows.Load(); n != 0 {
		t.Fatalf("a provisioned miss read %d repository records, want 0", n)
	}
}
