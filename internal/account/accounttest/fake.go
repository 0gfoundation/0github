// Package accounttest is a fake 0G account service for tests: email
// sign-in (the code is whatever Code says), wallet sign-in, users with a
// personal account, orgs, signed storage keys, balances, and card top-ups
// that a test marks paid.
package accounttest

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/repo"
)

// Expire ends every session, as their expiry does.
func (f *Fake) Expire() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = map[string]string{}
}

// Fake is the service. Its fields are guarded by mu; use its methods.
type Fake struct {
	*httptest.Server
	// TopupsOff answers the top-up routes 404, as a deployment without
	// [topups] does.
	TopupsOff bool
	// OrgsOff refuses new orgs, as a deployment without orgs_enabled does.
	OrgsOff bool
	// WalletHost, if set, is the only host a wallet's sign-in message may
	// name.
	WalletHost string
	// RevokeFails makes revoking a key fail, as an outage would.
	RevokeFails bool
	// OnKey, if set, hears of each key registered, as the storage layer
	// would learn of it.
	OnKey func(address, accountID, principal string)

	mu       sync.Mutex
	codes    map[string]string // address → the code mailed
	users    map[string]*user  // user id → user
	byEmail  map[string]string // address → user id
	sessions map[string]string // session → user id
	accounts map[string]*acct
	topups   map[string]*topup
	byWallet map[string]string // wallet (lower case) → user id
	nonces   map[string]bool   // wallet and key nonces not used yet
	keys     map[string]*key
	invites  map[string]*account.Invitation
}

type key struct {
	account.Key
	revoked bool
}

type user struct {
	id     string
	logins []account.Login
}

type acct struct {
	services map[string]string // service principal id → name
	account.Account
	members map[string]string // user id → role
	micros  int64
	linked  bool
	read    bool
	other   string // set: Pay bills only this other product, not storage
}

type topup struct {
	account string
	micros  int64
	paid    bool
	idem    string
}

// New starts a fake service; Close it when done.
func New() *Fake {
	f := &Fake{invites: map[string]*account.Invitation{}, codes: map[string]string{}, users: map[string]*user{}, byEmail: map[string]string{},
		sessions: map[string]string{}, accounts: map[string]*acct{}, topups: map[string]*topup{},
		byWallet: map[string]string{}, nonces: map[string]bool{}, keys: map[string]*key{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

func id() string {
	var b [16]byte
	rand.Read(b[:])
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// Code is the code last mailed to address.
func (f *Fake) Code(address string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.codes[strings.ToLower(address)]
}

// User is the id of the user address signs in as, "" if none yet.
func (f *Fake) User(address string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byEmail[strings.ToLower(address)]
}

// LinkWallet adds a wallet login to a user.
func (f *Fake) LinkWallet(userID, wallet string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.users[userID]
	u.logins = append(u.logins, account.Login{Kind: "wallet", Subject: strings.ToLower(wallet)})
	f.byWallet[strings.ToLower(wallet)] = userID
}

// Keys lists the keys registered, by address (lower case): whether each
// is revoked.
func (f *Fake) Keys() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for _, k := range f.keys {
		out[strings.ToLower(k.Address)] = k.revoked
	}
	return out
}

// Principal is a user's principal in an account.
func Principal(accountID, userID string) string { return "p-" + accountID[:8] + "-" + userID[:8] }

func (f *Fake) newUser(login account.Login) (string, *acct) {
	uid := id()
	f.users[uid] = &user{id: uid, logins: []account.Login{login}}
	a := &acct{Account: account.Account{ID: id(), Kind: "personal", Name: login.Subject, Status: "active"},
		members: map[string]string{uid: "owner"}}
	f.accounts[a.ID] = a
	return uid, a
}

func nonce() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// field is a line's value in a sign-in message: "Nonce: abc" → abc.
func field(msg, name string) string {
	for _, l := range strings.Split(msg, "\n") {
		if v, ok := strings.CutPrefix(l, name+": "); ok {
			return v
		}
	}
	return ""
}

// Personal is a user's personal account id.
func (f *Fake) Personal(userID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.accounts {
		if a.Kind == "personal" && a.members[userID] == "owner" {
			return a.ID
		}
	}
	return ""
}

// AddOrg makes an org account, with the id given ("": a new one) and
// members (user id → role), and answers its id.
func (f *Fake) AddOrg(accountID, name string, members map[string]string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if accountID == "" {
		accountID = id()
	}
	a := &acct{Account: account.Account{ID: accountID, Kind: "org", Name: name, Status: "active"}, members: members, linked: true}
	f.accounts[a.ID] = a
	return a.ID
}

// SetMicros sets an account's money in Pay.
func (f *Fake) SetMicros(accountID string, micros int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[accountID].micros = micros
}

// OnlyOther makes Pay bill an account for product alone, not storage: its
// balances list no storage entry.
func (f *Fake) OnlyOther(accountID, product string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[accountID].other = product
}

// Pay marks a top-up paid: Pay credits its account.
func (f *Fake) Pay(topupID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.topups[topupID]
	if !t.paid {
		t.paid = true
		f.accounts[t.account].micros += t.micros
	}
}

// Topups lists the top-ups opened, by id.
func (f *Fake) Topups() map[string]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int64{}
	for id, t := range f.topups {
		out[id] = t.micros
	}
	return out
}

func refuse(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": strings.ReplaceAll(code, "_", " ")}})
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&body)
	}
	str := func(k string) string { s, _ := body[k].(string); return s }
	p := r.URL.Path
	switch {
	case r.Method == "POST" && p == "/v1/auth/email/start":
		addr := strings.ToLower(str("address"))
		if !strings.Contains(addr, "@") {
			refuse(w, 400, "bad_login")
			return
		}
		var b [3]byte
		rand.Read(b[:])
		f.codes[addr] = hex.EncodeToString(b[:])
		w.WriteHeader(202)
		return
	case r.Method == "POST" && p == "/v1/auth/email/verify":
		addr := strings.ToLower(str("address"))
		if c, ok := f.codes[addr]; !ok || c != str("code") {
			refuse(w, 401, "bad_code")
			return
		}
		delete(f.codes, addr)
		uid, created := f.byEmail[addr], false
		if uid == "" {
			uid, _ = f.newUser(account.Login{Kind: "email", Subject: addr})
			created = true
			f.byEmail[addr] = uid
		}
		s := "sess-" + id()
		f.sessions[s] = uid
		answer(w, 200, account.SignIn{Session: s, ExpiresAt: time.Now().Add(24 * time.Hour).Unix(), UserID: uid, Created: created, EmailBound: true})
		return
	case r.Method == "POST" && p == "/v1/auth/wallet/nonce":
		n := nonce()
		f.nonces[n] = true
		answer(w, 200, map[string]string{"nonce": n})
		return
	case r.Method == "POST" && p == "/v1/auth/wallet/verify":
		msg := str("message")
		lines := strings.Split(msg, "\n")
		n := field(msg, "Nonce")
		host, _, _ := strings.Cut(lines[0], " ")
		wallet := ""
		if len(lines) > 1 {
			wallet = strings.ToLower(lines[1])
		}
		signer, err := repo.RecoverText(msg, str("signature"))
		if !f.nonces[n] || err != nil || strings.ToLower(signer) != wallet || (f.WalletHost != "" && host != f.WalletHost) {
			refuse(w, 401, "signin_refused")
			return
		}
		delete(f.nonces, n)
		uid, created := f.byWallet[wallet], false
		if uid == "" {
			uid, _ = f.newUser(account.Login{Kind: "wallet", Subject: wallet})
			created = true
			f.byWallet[wallet] = uid
		}
		s := "sess-" + id()
		f.sessions[s] = uid
		answer(w, 200, account.SignIn{Session: s, ExpiresAt: time.Now().Add(24 * time.Hour).Unix(), UserID: uid, Created: created})
		return
	}
	uid := f.sessions[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if uid == "" {
		code := "invalid_credential" // as the service answers routes that also take keys
		if p == "/v1/me" {
			code = "invalid_session"
		}
		refuse(w, 401, code)
		return
	}
	segs := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case r.Method == "GET" && p == "/v1/me":
		answer(w, 200, account.Me{UserID: uid, EmailBound: true, Logins: f.users[uid].logins})
	case r.Method == "POST" && p == "/v1/orgs":
		if f.OrgsOff {
			refuse(w, 403, "orgs_disabled")
			return
		}
		if str("name") == "" {
			refuse(w, 400, "bad_name")
			return
		}
		a := &acct{Account: account.Account{ID: id(), Kind: "org", Name: str("name"), Status: "active"}, members: map[string]string{uid: "owner"}}
		f.accounts[a.ID] = a
		v := a.Account
		v.Role, v.PrincipalID = "owner", Principal(a.ID, uid)
		answer(w, 201, v)
	case r.Method == "POST" && p == "/v1/keys/nonce":
		n := nonce()
		f.nonces[n] = true
		answer(w, 200, map[string]string{"nonce": n})
	case r.Method == "DELETE" && len(segs) == 3 && segs[1] == "keys":
		if f.RevokeFails {
			refuse(w, 503, "unavailable")
			return
		}
		k := f.keys[segs[2]]
		if k == nil || f.accounts[k.AccountID].members[uid] == "" {
			refuse(w, 404, "no_such_key")
			return
		}
		k.revoked = true
		w.WriteHeader(204)
	case r.Method == "GET" && p == "/v1/accounts":
		var list []account.Account
		for _, a := range f.accounts {
			if role, ok := a.members[uid]; ok {
				v := a.Account
				v.Role = role
				v.PrincipalID = Principal(a.ID, uid)
				if a.Kind == "personal" {
					list = append([]account.Account{v}, list...)
				} else {
					list = append(list, v)
				}
			}
		}
		answer(w, 200, map[string]any{"accounts": list})
	case r.Method == "GET" && p == "/v1/me/invitations":
		list := []account.Invitation{}
		for _, inv := range f.invites {
			if inv.Status == "open" && f.addressedTo(inv, uid) {
				list = append(list, *inv)
			}
		}
		answer(w, 200, map[string]any{"invitations": list})
	case r.Method == "POST" && len(segs) == 5 && segs[1] == "me" && segs[2] == "invitations":
		inv := f.invites[segs[3]]
		if inv == nil || !f.addressedTo(inv, uid) {
			refuse(w, 404, "no_such_invitation")
			return
		}
		if inv.Status != "open" {
			refuse(w, 409, "invitation_closed")
			return
		}
		switch segs[4] {
		case "accept":
			inv.Status = "accepted"
			a := f.accounts[inv.AccountID]
			a.members[uid] = inv.Role
			v := a.Account
			v.Role, v.PrincipalID = inv.Role, Principal(a.ID, uid)
			answer(w, 200, v)
		case "decline":
			inv.Status = "declined"
			w.WriteHeader(204)
		default:
			refuse(w, 404, "not_found")
		}
	case len(segs) >= 4 && segs[1] == "accounts":
		a := f.accounts[segs[2]]
		if a == nil || a.members[uid] == "" {
			refuse(w, 404, "not_found")
			return
		}
		role := a.members[uid]
		money := role == "owner" || role == "billing"
		switch {
		case r.Method == "GET" && len(segs) == 4 && segs[3] == "balance":
			if !money {
				refuse(w, 403, "forbidden")
				return
			}
			a.linked = true
			product := "storage"
			if a.other != "" {
				product = a.other
			}
			answer(w, 200, map[string]any{"balances": []account.Balance{{Product: product, SpendableMicros: a.micros,
				LiveMicros: a.micros, ReadAt: time.Now().Unix(), Linked: true}}})
		case (segs[3] == "invitations" || segs[3] == "members" || segs[3] == "services") && a.Kind == "personal":
			refuse(w, 409, "personal_account")
		case r.Method == "POST" && len(segs) == 4 && segs[3] == "services":
			if role != "owner" && role != "admin" {
				refuse(w, 403, "forbidden")
				return
			}
			if a.services == nil {
				a.services = map[string]string{}
			}
			sid := "svc-" + id()
			a.services[sid] = str("name")
			answer(w, 201, account.Service{ID: sid, Name: str("name")})
		case r.Method == "GET" && len(segs) == 4 && segs[3] == "services":
			list := []account.Service{}
			for sid, n := range a.services {
				list = append(list, account.Service{ID: sid, Name: n})
			}
			answer(w, 200, map[string]any{"services": list})
		case r.Method == "POST" && len(segs) == 4 && segs[3] == "invitations":
			kind, invitee, irole := str("invitee_kind"), str("invitee"), str("role")
			if role != "owner" && role != "admin" || role == "admin" && (irole == "owner" || irole == "admin") {
				refuse(w, 403, "forbidden")
				return
			}
			switch irole {
			case "owner", "admin", "billing", "member":
			default:
				refuse(w, 400, "bad_role")
				return
			}
			if kind == "email" {
				invitee = strings.ToLower(invitee)
			}
			if kind == "wallet" {
				invitee = strings.ToLower(invitee)
			}
			ok := kind == "user" && f.users[invitee] != nil || kind == "email" && strings.Contains(invitee, "@") ||
				kind == "wallet" && len(invitee) == 42 && strings.HasPrefix(invitee, "0x")
			if !ok {
				refuse(w, 400, "bad_invitee")
				return
			}
			probe := &account.Invitation{InviteeKind: kind, Invitee: invitee}
			for u := range a.members {
				if f.addressedTo(probe, u) {
					refuse(w, 409, "already_member")
					return
				}
			}
			for _, inv := range f.invites {
				if inv.AccountID == a.ID && inv.Status == "open" && inv.InviteeKind == kind && inv.Invitee == invitee {
					refuse(w, 409, "already_invited")
					return
				}
			}
			now := time.Now().Unix()
			inv := &account.Invitation{ID: "inv-" + id(), AccountID: a.ID, AccountName: a.Name, Role: irole, InviteeKind: kind,
				Invitee: invitee, InviterID: uid, Status: "open", CreatedAt: now, ExpiresAt: now + 7*86400}
			f.invites[inv.ID] = inv
			answer(w, 201, inv)
		case r.Method == "GET" && len(segs) == 4 && segs[3] == "invitations":
			if role != "owner" && role != "admin" {
				refuse(w, 403, "forbidden")
				return
			}
			list := []account.Invitation{}
			for _, inv := range f.invites {
				if inv.AccountID == a.ID && inv.Status == "open" {
					list = append(list, *inv)
				}
			}
			answer(w, 200, map[string]any{"invitations": list})
		case r.Method == "DELETE" && len(segs) == 5 && segs[3] == "invitations":
			inv := f.invites[segs[4]]
			if inv == nil || inv.AccountID != a.ID {
				refuse(w, 404, "no_such_invitation")
				return
			}
			if role != "owner" && role != "admin" {
				refuse(w, 403, "forbidden")
				return
			}
			if inv.Status != "open" {
				refuse(w, 409, "invitation_closed")
				return
			}
			inv.Status = "withdrawn"
			w.WriteHeader(204)
		case r.Method == "GET" && len(segs) == 4 && segs[3] == "members":
			list := []account.Member{}
			for u, rl := range a.members {
				list = append(list, account.Member{UserID: u, Role: rl, PrincipalID: Principal(a.ID, u)})
			}
			answer(w, 200, map[string]any{"members": list})
		case (r.Method == "PATCH" || r.Method == "DELETE") && len(segs) == 5 && segs[3] == "members":
			target := segs[4]
			cur, ok := a.members[target]
			if !ok {
				refuse(w, 404, "no_such_member")
				return
			}
			leaving := r.Method == "DELETE" && target == uid
			if !leaving && (role != "owner" && role != "admin" || role == "admin" && (cur == "owner" || cur == "admin" || str("role") == "owner" || str("role") == "admin")) {
				refuse(w, 403, "forbidden")
				return
			}
			if cur == "owner" && (r.Method == "DELETE" || str("role") != "owner") {
				owners := 0
				for _, rl := range a.members {
					if rl == "owner" {
						owners++
					}
				}
				if owners <= 1 {
					refuse(w, 409, "last_owner")
					return
				}
			}
			if r.Method == "PATCH" {
				a.members[target] = str("role")
			} else {
				delete(a.members, target)
				for _, k := range f.keys {
					if k.AccountID == a.ID && k.PrincipalID == Principal(a.ID, target) {
						k.revoked = true
					}
				}
			}
			w.WriteHeader(204)
		case r.Method == "POST" && len(segs) == 4 && segs[3] == "keys":
			addr, n, principal := str("address"), str("nonce"), str("principal_id")
			signer, err := repo.RecoverText(account.KeyMessage(a.ID, principal, n), str("signature"))
			switch {
			case role == "billing" || principal != Principal(a.ID, uid) && !((role == "owner" || role == "admin") && a.services[principal] != ""):
				refuse(w, 403, "forbidden")
				return
			case !f.nonces[n]:
				refuse(w, 400, "bad_nonce")
				return
			case err != nil || !strings.EqualFold(signer, addr):
				refuse(w, 400, "bad_proof")
				return
			}
			delete(f.nonces, n)
			for _, k := range f.keys {
				if strings.EqualFold(k.Address, addr) {
					refuse(w, 409, "key_taken")
					return
				}
			}
			k := &key{Key: account.Key{ID: id(), Address: addr, AccountID: a.ID, PrincipalID: principal}}
			f.keys[k.ID] = k
			if f.OnKey != nil {
				f.OnKey(addr, a.ID, principal)
			}
			answer(w, 201, k.Key)
		case segs[3] == "topups" && f.TopupsOff:
			refuse(w, 404, "not_found")
		case r.Method == "POST" && len(segs) == 4 && segs[3] == "topups":
			if !money {
				refuse(w, 403, "forbidden")
				return
			}
			m, _ := body["amount_micros"].(float64)
			idem := r.Header.Get("Idempotency-Key")
			for tid, t := range f.topups {
				if idem != "" && t.idem == idem {
					answer(w, 201, account.Topup{ID: tid, URL: "https://checkout.stripe.test/c/pay/" + tid})
					return
				}
			}
			if m < account.MinTopup || m > account.MaxTopup {
				refuse(w, 400, "bad_amount")
				return
			}
			tid := "cs_test_" + strings.ReplaceAll(id(), "-", "")
			f.topups[tid] = &topup{account: a.ID, micros: int64(m), idem: idem}
			answer(w, 201, account.Topup{ID: tid, URL: "https://checkout.stripe.test/c/pay/" + tid})
		case r.Method == "GET" && len(segs) == 5 && segs[3] == "topups":
			t := f.topups[segs[4]]
			if t == nil || t.account != a.ID || !money {
				refuse(w, 404, "not_found")
				return
			}
			credited := int64(0)
			if t.paid {
				credited = t.micros
			}
			answer(w, 200, account.TopupStatus{Paid: t.paid, CreditedMicros: credited})
		default:
			refuse(w, 404, "not_found")
		}
	default:
		refuse(w, 404, "not_found")
	}
}

// addressedTo says whether an invitation names the user: by id, by one of
// its email logins, or by a wallet it signs in with.
func (f *Fake) addressedTo(inv *account.Invitation, uid string) bool {
	switch inv.InviteeKind {
	case "user":
		return inv.Invitee == uid
	case "email":
		return f.byEmail[strings.ToLower(inv.Invitee)] == uid
	case "wallet":
		return f.byWallet[strings.ToLower(inv.Invitee)] == uid
	}
	return false
}

// AcceptAll accepts every open invitation to the user, as another console
// would.
func (f *Fake) AcceptAll(userID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, inv := range f.invites {
		if inv.Status == "open" && f.addressedTo(inv, userID) {
			inv.Status = "accepted"
			f.accounts[inv.AccountID].members[userID] = inv.Role
		}
	}
}

// Role is a user's role in an account, "" for none.
func (f *Fake) Role(accountID, userID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.accounts[accountID]; a != nil {
		return a.members[userID]
	}
	return ""
}
