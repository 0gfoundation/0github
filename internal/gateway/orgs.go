package gateway

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
	"github.com/0gfoundation/0github/internal/store"
)

// verifyLink checks a Link signed by wallet: both signatures, its age, and,
// with 0G, the key's account and principal. It returns the key to record.
func (s *Server) verifyLink(ctx context.Context, l Link, wallet string) (org.Key, store.KeyInfo, error) {
	var none org.Key
	if repo.Addr(l.Wallet) == "" || repo.Addr(l.Wallet) != repo.Addr(wallet) {
		return none, store.KeyInfo{}, fail(http.StatusForbidden, "the link is for %s, signed by %s", l.Wallet, wallet)
	}
	if d := s.now().Sub(time.Unix(l.Time, 0)); d > LinkWindow || d < -LinkWindow {
		return none, store.KeyInfo{}, fail(http.StatusBadRequest, "the link was made %v ago: make it again", d.Round(time.Second))
	}
	msg := LinkMessage(l.Org, l.Wallet, l.Key, l.Time)
	pub, err := repo.RecoverTextPub(msg, l.KeySig)
	if err != nil || crypto.PubkeyToAddress(*pub).Hex() != repo.Addr(l.Key) {
		return none, store.KeyInfo{}, fail(http.StatusBadRequest, "the link's key signature is not %s's", l.Key)
	}
	if got, err := repo.RecoverText(msg, l.WalletSig); err != nil || got != repo.Addr(l.Wallet) {
		return none, store.KeyInfo{}, fail(http.StatusBadRequest, "the link's wallet signature is not %s's", l.Wallet)
	}
	ki, err := s.Ledger.Standing(ctx, l.Standing)
	if err != nil {
		return none, store.KeyInfo{}, fail(http.StatusBadRequest, "0G does not vouch for the key: %v", err)
	}
	if ki.Address != repo.Addr(l.Key) {
		return none, store.KeyInfo{}, fail(http.StatusBadRequest, "the standing proof is %s's, not %s's", ki.Address, l.Key)
	}
	return org.Key{Address: ki.Address, PubKey: hex.EncodeToString(crypto.FromECDSAPub(pub)),
		Principal: ki.Principal, Linked: s.now().Unix()}, ki, nil
}

func (s *Server) createOrg(w http.ResponseWriter, r *http.Request) {
	var req CreateOrgRequest
	c, err := s.authJSON(r, &req)
	if err == nil {
		err = s.doCreateOrg(r.Context(), c, req)
		s.logf("create org %s by %s: %v", req.Name, c.User, err)
	}
	s.reply(w, map[string]string{"org": "created"}, err)
}

// doCreateOrg registers an organization: the caller's linked storage key
// created its stream, so the stream's owner is the key's account, and made
// the gateway a writer of it.
func (s *Server) doCreateOrg(ctx context.Context, c caller, req CreateOrgRequest) error {
	if req.Kind == "" {
		req.Kind = org.KindOrg
	}
	if req.Kind != org.KindOrg && req.Kind != org.KindPersonal {
		return fail(http.StatusBadRequest, "kind %q: want org or personal", req.Kind)
	}
	// The same names as the web form: valid, and none of the site's own
	// paths (install.sh, #70).
	if err := checkName(req.Name); err != nil {
		return fail(http.StatusBadRequest, "organization name %q: %v", req.Name, err)
	}
	if req.Link.Org != req.Name {
		return fail(http.StatusBadRequest, "a link for another organization than %q", req.Name)
	}
	if c.KeyOrg != "" {
		return fail(http.StatusForbidden, "sign with your wallet, not a storage key")
	}
	key, ki, err := s.verifyLink(ctx, req.Link, c.Signer)
	if err != nil {
		return err
	}
	info, err := s.Ledger.Stream(ctx, req.Stream)
	if err != nil {
		return err
	}
	switch {
	case info.Owner != ki.Account:
		return fail(http.StatusForbidden, "stream %s is account %s's, not %s's (the key's)", req.Stream, info.Owner, ki.Account)
	case info.Creator != ki.Principal:
		return fail(http.StatusForbidden, "stream %s was created by another principal than the key's", req.Stream)
	case s.Principal != "" && !slices.Contains(info.Writers, s.Principal):
		return fail(http.StatusBadRequest, "make the gateway's principal %s a writer of stream %s first", s.Principal, req.Stream)
	}
	now := s.now().Unix()
	return s.registry().Create(ctx,
		org.Record{Name: req.Name, Account: ki.Account, Stream: req.Stream, Kind: req.Kind, Created: now},
		org.MemberRec{User: c.User, Keys: []org.Key{key}, Added: now, By: c.User})
}

func (s *Server) getOrg(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := s.reader(r)
	var resp *OrgResponse
	if err == nil {
		resp, err = s.orgView(ctx, c, r.PathValue("org"))
	}
	s.reply(w, resp, err)
}

// orgView is an organization as c sees it.
func (s *Server) orgView(ctx context.Context, c caller, name string) (*OrgResponse, error) {
	rec, err := s.registry().Lookup(ctx, name)
	if err != nil {
		return nil, err
	}
	role, err := s.orgRole(ctx, rec, c.User)
	if err != nil {
		return nil, err
	}
	resp := &OrgResponse{Org: *rec, Role: role, Repos: []RepoSummary{}}
	if rec.Pending() {
		if role != "" {
			resp.Members = []org.MemberRec{{User: rec.Owner, Role: org.Owner, Added: rec.Created}}
		}
		return resp, nil
	}
	if resp.Maintenance, err = org.GetMaint(ctx, s.Streams, *rec); err != nil {
		return nil, err
	}
	if role != "" {
		if resp.Members, err = org.Members(ctx, s.Streams, *rec); err != nil {
			return nil, err
		}
	}
	repos, err := org.Repos(ctx, s.Streams, *rec)
	if err != nil {
		return nil, err
	}
	var ring *org.Keyring
	for _, rr := range repos {
		name := rr.Name
		if rr.Visibility == org.Private {
			if role == "" {
				continue
			}
			if ring == nil {
				if ring, err = s.keyring(ctx, rec); err != nil {
					return nil, err
				}
			}
			if name, err = ring.OpenName(rr); err != nil {
				return nil, err
			}
		}
		resp.Repos = append(resp.Repos, RepoSummary{Name: name, Visibility: rr.Visibility, Created: rr.Created})
	}
	slices.SortFunc(resp.Repos, func(a, b RepoSummary) int { return int(b.Created - a.Created) })
	return resp, nil
}

func (s *Server) orgMembers(w http.ResponseWriter, r *http.Request) {
	var req MemberRequest
	c, err := s.authJSON(r, &req)
	if err == nil {
		err = s.setOrgMember(r.Context(), c, r.PathValue("org"), req.Address, req.Role)
		s.logf("org %s: %s → %s by %s: %v", r.PathValue("org"), req.Address, req.Role, c.User, err)
	}
	s.reply(w, map[string]string{"members": "updated"}, err)
}

// setOrgMember adds, changes or (role "none") removes a member. Removing one
// starts a new content key epoch, wrapped to everyone left, in the same
// transaction: what is pushed from then on is sealed from them.
func (s *Server) setOrgMember(ctx context.Context, c caller, orgName, addr, roleName string) error {
	rec, err := s.registry().Lookup(ctx, orgName)
	if err != nil {
		return err
	}
	if c.KeyOrg != "" && c.KeyOrg != rec.Name {
		return fmt.Errorf("%w: that storage key is %s's", repo.ErrForbidden, c.KeyOrg)
	}
	var role org.Role
	if roleName != "none" {
		if role, err = org.ParseRole(roleName); err != nil {
			return fail(http.StatusBadRequest, "%v", err)
		}
	}
	ring, err := s.keyring(ctx, rec)
	if err != nil {
		return err
	}
	return s.registry().SetMember(ctx, *rec, c.User, addr, role, s.now().Unix(),
		func(tx store.MultiTx, removed *org.MemberRec) error {
			epochs := ring.Epochs()
			if removed == nil || len(epochs) == 0 {
				return nil
			}
			k, err := seal.NewKey()
			if err != nil {
				return err
			}
			next := epochs[0] + 1
			if err := s.wrapToAll(ctx, tx, rec, next, k, removed); err != nil {
				return err
			}
			return org.SetEpoch(tx, *rec, next)
		})
}

func (s *Server) linkKey(w http.ResponseWriter, r *http.Request) {
	var l Link
	c, err := s.authJSON(r, &l)
	if err == nil {
		err = s.doLinkKey(r.Context(), c, r.PathValue("org"), l)
		s.logf("org %s: link %s to %s: %v", r.PathValue("org"), l.Key, c.User, err)
	}
	s.reply(w, map[string]string{"key": "linked"}, err)
}

// doLinkKey links a member's storage key of the organization's account, and
// wraps every content key of the organization to it.
func (s *Server) doLinkKey(ctx context.Context, c caller, orgName string, l Link) error {
	rec, err := s.registry().Lookup(ctx, orgName)
	if err != nil {
		return err
	}
	if l.Org != rec.Name || c.KeyOrg != "" {
		return fail(http.StatusBadRequest, "a link for %s, signed by the member's wallet", rec.Name)
	}
	key, ki, err := s.verifyLink(ctx, l, c.Signer)
	if err != nil {
		return err
	}
	if ki.Account != rec.Account {
		return fail(http.StatusForbidden, "key %s is account %s's, not %s's (%s's)", ki.Address, ki.Account, rec.Account, rec.Name)
	}
	return s.linkWithWraps(ctx, rec, c.User, key)
}

// linkWithWraps links user's storage key in the organization and wraps
// every content key of the organization to it, in one transaction.
func (s *Server) linkWithWraps(ctx context.Context, rec *org.Record, user string, key org.Key) error {
	ring, err := s.keyring(ctx, rec)
	if err != nil {
		return err
	}
	pub, err := pubOf(key)
	if err != nil {
		return err
	}
	return s.registry().LinkKey(ctx, *rec, user, key, func(tx store.MultiTx) error {
		for _, e := range ring.Epochs() {
			ck, _ := ring.Content(e)
			wrapped, err := seal.Wrap(pub, ck)
			if err != nil {
				return err
			}
			if err := org.PutWrap(tx, *rec, org.Wrap{Epoch: e, Address: key.Address, Wrapped: wrapped}); err != nil {
				return err
			}
		}
		return nil
	})
}

func pubOf(k org.Key) (*ecdsa.PublicKey, error) {
	b, err := hex.DecodeString(k.PubKey)
	if err != nil {
		return nil, err
	}
	return crypto.UnmarshalPubkey(b)
}

// wrapToAll wraps an epoch's content key to the gateway and to every linked
// key of every member but except, in tx (whose own writes it sees).
func (s *Server) wrapToAll(ctx context.Context, tx store.MultiTx, rec *org.Record, epoch uint32, key []byte, except *org.MemberRec) error {
	members, err := org.MembersIn(ctx, tx, *rec)
	if err != nil {
		return err
	}
	targets := map[string]*ecdsa.PublicKey{s.address(): &s.Key.PublicKey}
	for _, m := range members {
		if except != nil && m.User == except.User {
			continue
		}
		for _, k := range m.Keys {
			pub, err := pubOf(k)
			if err != nil {
				return err
			}
			targets[k.Address] = pub
		}
	}
	for addr, pub := range targets {
		wrapped, err := seal.Wrap(pub, key)
		if err != nil {
			return err
		}
		if err := org.PutWrap(tx, *rec, org.Wrap{Epoch: epoch, Address: addr, Wrapped: wrapped}); err != nil {
			return err
		}
	}
	return nil
}
