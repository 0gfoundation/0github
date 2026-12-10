// Package account is a client of the 0G account service, the part of it a
// console uses for a signed-in person: email and wallet sign-in, the user,
// their accounts, a new org account, registering and revoking a storage
// key, an account's balance, and card top-ups through 0G Pay.
//
// The gateway calls it on the person's behalf, from the server: the account
// service answers no other site's browser (no CORS), so the gateway holds
// the 0G session, sealed in the person's cookie, and never shows it to the
// page (design: docs/design/accounts-orgs-private-repos.md §12).
//
// Money is integer micro-USD, times unix seconds, as the service answers.
package account

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls one account service.
type Client struct {
	// Base is the service's URL, https://host[:port], no path.
	Base string
	// HTTP is the client to call it with; nil: one with a 30 s timeout.
	HTTP *http.Client
}

// Error is a refusal: the status and the service's stable code.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("0G account service: %s (%s)", e.Message, e.Code)
	}
	return fmt.Sprintf("0G account service: %d %s", e.Status, e.Code)
}

// Code is err's refusal code, "" if it is not a refusal.
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// Status is err's HTTP status, 0 if it is not a refusal.
func Status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// SignIn is a sign-in's answer.
type SignIn struct {
	Session    string `json:"session"`
	ExpiresAt  int64  `json:"expires_at"`
	UserID     string `json:"user_id"`
	Created    bool   `json:"created"` // this sign-in made the user (and their personal account)
	EmailBound bool   `json:"email_bound"`
}

// Login is one way a user signs in: kind email, wallet, google or github.
type Login struct {
	Kind    string `json:"kind"`
	Subject string `json:"subject"` // the address, for email and wallet
}

// Me is the signed-in user.
type Me struct {
	UserID     string  `json:"user_id"`
	CreatedAt  int64   `json:"created_at"`
	EmailBound bool    `json:"email_bound"`
	Logins     []Login `json:"logins"`
}

// Logins of a kind.
func (m *Me) LoginsOf(kind string) []string {
	var out []string
	for _, l := range m.Logins {
		if l.Kind == kind {
			out = append(out, l.Subject)
		}
	}
	return out
}

// Account is one the user is a member of, with their role and principal.
type Account struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // personal or org
	Name        string `json:"name"`
	Status      string `json:"status"` // active, closing or closed
	Role        string `json:"role"`   // owner, admin, billing or member
	PrincipalID string `json:"principal_id"`
}

// SeesMoney says whether the role may read the balance and top up: owners
// and billing managers.
func (a Account) SeesMoney() bool { return a.Role == "owner" || a.Role == "billing" }

// Balance is an account's money for one product, as last read from 0G Pay.
type Balance struct {
	Product         string `json:"product"`
	SpendableMicros int64  `json:"spendable_micros"`
	DebtMicros      int64  `json:"debt_micros"`
	LiveMicros      int64  `json:"live_micros"`
	RecurringMicros int64  `json:"recurring_micros"` // a day, for what is kept
	RunwaySecs      int64  `json:"runway_secs"`      // 0: lasts (nothing recurs)
	ReadAt          int64  `json:"read_at"`          // 0: not read yet, so not $0
	Linked          bool   `json:"linked"`
}

// Pending says the balance was not read from Pay yet: show it as pending,
// not as zero.
func (b Balance) Pending() bool { return b.ReadAt == 0 }

// Topup is a card top-up opened at Stripe: send the person to URL.
type Topup struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// TopupStatus says whether a top-up was paid, and what it credited.
type TopupStatus struct {
	Paid           bool  `json:"paid"`
	CreditedMicros int64 `json:"credited_micros"`
}

// Top-up bounds 0G Pay takes today, in micro-USD: $0.50 to $10,000, whole
// cents.
const (
	MinTopup = 500_000
	MaxTopup = 10_000_000_000
)

// EmailStart has the service mail a sign-in code to address.
func (c *Client) EmailStart(ctx context.Context, address string) error {
	return c.call(ctx, "", http.MethodPost, "/v1/auth/email/start", map[string]string{"address": address}, "", nil)
}

// EmailVerify signs in with the mailed code. A new address makes a new user
// with a personal account.
func (c *Client) EmailVerify(ctx context.Context, address, code string) (*SignIn, error) {
	var s SignIn
	if err := c.call(ctx, "", http.MethodPost, "/v1/auth/email/verify", map[string]string{"address": address, "code": code}, "", &s); err != nil {
		return nil, err
	}
	if s.Session == "" || s.UserID == "" {
		return nil, fmt.Errorf("0G account service: the sign-in answered no session")
	}
	return &s, nil
}

// Me is the session's user.
func (c *Client) Me(ctx context.Context, session string) (*Me, error) {
	var m Me
	return &m, c.call(ctx, session, http.MethodGet, "/v1/me", nil, "", &m)
}

// Accounts lists the user's accounts, the personal one first.
func (c *Client) Accounts(ctx context.Context, session string) ([]Account, error) {
	var out struct {
		Accounts []Account `json:"accounts"`
	}
	return out.Accounts, c.call(ctx, session, http.MethodGet, "/v1/accounts", nil, "", &out)
}

// Balances is an account's money, one per product that reported usage.
func (c *Client) Balances(ctx context.Context, session, accountID string) ([]Balance, error) {
	var out struct {
		Balances []Balance `json:"balances"`
	}
	return out.Balances, c.call(ctx, session, http.MethodGet, "/v1/accounts/"+url.PathEscape(accountID)+"/balance", nil, "", &out)
}

// StartTopup opens a card top-up of micros (whole cents) crediting the
// account. idem makes a retry answer the same checkout.
func (c *Client) StartTopup(ctx context.Context, session, accountID string, micros int64, idem string) (*Topup, error) {
	if micros < MinTopup || micros > MaxTopup || micros%10_000 != 0 {
		return nil, fmt.Errorf("a top-up is $0.50 to $10,000, in whole cents")
	}
	var t Topup
	if err := c.call(ctx, session, http.MethodPost, "/v1/accounts/"+url.PathEscape(accountID)+"/topups",
		map[string]int64{"amount_micros": micros}, idem, &t); err != nil {
		return nil, err
	}
	if u, err := url.Parse(t.URL); err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("0G account service: the top-up answered no https checkout page")
	}
	return &t, nil
}

// TopupStatus asks whether a top-up was paid.
func (c *Client) TopupStatus(ctx context.Context, session, accountID, topup string) (*TopupStatus, error) {
	var s TopupStatus
	return &s, c.call(ctx, session, http.MethodGet,
		"/v1/accounts/"+url.PathEscape(accountID)+"/topups/"+url.PathEscape(topup), nil, "", &s)
}

// WalletNonce is a nonce for a wallet's Sign-In with Ethereum message.
func (c *Client) WalletNonce(ctx context.Context) (string, error) {
	var out struct {
		Nonce string `json:"nonce"`
	}
	if err := c.call(ctx, "", http.MethodPost, "/v1/auth/wallet/nonce", nil, "", &out); err != nil {
		return "", err
	}
	if out.Nonce == "" {
		return "", fmt.Errorf("0G account service: the wallet nonce answered none")
	}
	return out.Nonce, nil
}

// WalletVerify signs in with a wallet's signature over an EIP-4361
// message carrying a WalletNonce. A new wallet makes a new user with a
// personal account.
func (c *Client) WalletVerify(ctx context.Context, message, signature string) (*SignIn, error) {
	var s SignIn
	if err := c.call(ctx, "", http.MethodPost, "/v1/auth/wallet/verify", map[string]string{"message": message, "signature": signature}, "", &s); err != nil {
		return nil, err
	}
	if s.Session == "" || s.UserID == "" {
		return nil, fmt.Errorf("0G account service: the sign-in answered no session")
	}
	return &s, nil
}

// CreateOrg makes an org account named name; the session's user owns it.
func (c *Client) CreateOrg(ctx context.Context, session, name, idem string) (*Account, error) {
	var a Account
	if err := c.call(ctx, session, http.MethodPost, "/v1/orgs", map[string]string{"name": name}, idem, &a); err != nil {
		return nil, err
	}
	if a.ID == "" {
		return nil, fmt.Errorf("0G account service: the new org answered no id")
	}
	return &a, nil
}

// KeyNonce is a single-use nonce for a key's registration.
func (c *Client) KeyNonce(ctx context.Context, session string) (string, error) {
	var out struct {
		Nonce string `json:"nonce"`
	}
	if err := c.call(ctx, session, http.MethodPost, "/v1/keys/nonce", nil, "", &out); err != nil {
		return "", err
	}
	return out.Nonce, nil
}

// KeyMessage is what a signed key signs (EIP-191) to register.
func KeyMessage(accountID, principal, nonce string) string {
	return fmt.Sprintf("0G account key\naccount: %s\nprincipal: %s\nnonce: %s", accountID, principal, nonce)
}

// NewKey is a signed product key to register: its address, the nonce
// it signed with, and its signature over KeyMessage.
type NewKey struct {
	Principal string
	Name      string
	Products  []string
	Address   string
	Nonce     string
	Signature string
}

// Key is a registered key.
type Key struct {
	ID          string `json:"id"`
	Address     string `json:"address"`
	AccountID   string `json:"account_id"`
	PrincipalID string `json:"principal_id"`
}

// RegisterKey registers a signed product key in an account.
func (c *Client) RegisterKey(ctx context.Context, session, accountID string, k NewKey) (*Key, error) {
	body := map[string]any{"type": "signed", "purpose": "product", "principal_id": k.Principal, "name": k.Name,
		"products": k.Products, "address": k.Address, "nonce": k.Nonce, "signature": k.Signature}
	var out Key
	if err := c.call(ctx, session, http.MethodPost, "/v1/accounts/"+url.PathEscape(accountID)+"/keys", body, "", &out); err != nil {
		return nil, err
	}
	if out.ID == "" {
		return nil, fmt.Errorf("0G account service: the new key answered no id")
	}
	return &out, nil
}

// RevokeKey revokes a key at once.
func (c *Client) RevokeKey(ctx context.Context, session, keyID string) error {
	return c.call(ctx, session, http.MethodDelete, "/v1/keys/"+url.PathEscape(keyID), nil, "", nil)
}

// NewIdempotencyKey is 16 random bytes in hex.
func NewIdempotencyKey() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

const maxAnswer = 1 << 20

func (c *Client) call(ctx context.Context, session, method, path string, body any, idem string, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.Base, "/")+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if session != "" {
		req.Header.Set("Authorization", "Bearer "+session)
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("0G account service: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return fmt.Errorf("0G account service: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		json.Unmarshal(data, &e)
		code := e.Error.Code
		if code == "" {
			code = http.StatusText(resp.StatusCode)
		}
		return &Error{Status: resp.StatusCode, Code: code, Message: e.Error.Message}
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("0G account service: malformed answer to %s %s: %w", method, path, err)
	}
	return nil
}

// Invitation is an open invitation to join an org account.
type Invitation struct {
	ID          string `json:"id"`
	AccountID   string `json:"account_id"`
	AccountName string `json:"account_name"`
	Role        string `json:"role"`
	InviteeKind string `json:"invitee_kind"` // user, email or wallet
	Invitee     string `json:"invitee"`
	InviterID   string `json:"inviter_id"`
	Status      string `json:"status"`
	CreatedAt   int64  `json:"created_at"`
	ExpiresAt   int64  `json:"expires_at"`
}

// Member is a member of an account.
type Member struct {
	UserID      string `json:"user_id"`
	Role        string `json:"role"`
	PrincipalID string `json:"principal_id"`
	JoinedAt    int64  `json:"joined_at"`
}

// Invite invites someone to an org account: kind is user (a 0G user id),
// email or wallet; role is owner, admin, billing or member.
func (c *Client) Invite(ctx context.Context, session, accountID, kind, invitee, role, idem string) (*Invitation, error) {
	var inv Invitation
	body := map[string]string{"invitee_kind": kind, "invitee": invitee, "role": role}
	return &inv, c.call(ctx, session, http.MethodPost, "/v1/accounts/"+url.PathEscape(accountID)+"/invitations", body, idem, &inv)
}

// Invitations lists an account's open invitations.
func (c *Client) Invitations(ctx context.Context, session, accountID string) ([]Invitation, error) {
	var out struct {
		Invitations []Invitation `json:"invitations"`
	}
	return out.Invitations, c.call(ctx, session, http.MethodGet, "/v1/accounts/"+url.PathEscape(accountID)+"/invitations", nil, "", &out)
}

// Withdraw withdraws an open invitation.
func (c *Client) Withdraw(ctx context.Context, session, accountID, invID string) error {
	return c.call(ctx, session, http.MethodDelete, "/v1/accounts/"+url.PathEscape(accountID)+"/invitations/"+url.PathEscape(invID), nil, "", nil)
}

// MyInvitations lists the open invitations to the session's user: to its
// id or to any of its logins.
func (c *Client) MyInvitations(ctx context.Context, session string) ([]Invitation, error) {
	var out struct {
		Invitations []Invitation `json:"invitations"`
	}
	return out.Invitations, c.call(ctx, session, http.MethodGet, "/v1/me/invitations", nil, "", &out)
}

// Accept accepts an invitation: the user joins the account.
func (c *Client) Accept(ctx context.Context, session, invID string) error {
	return c.call(ctx, session, http.MethodPost, "/v1/me/invitations/"+url.PathEscape(invID)+"/accept", nil, "", nil)
}

// Decline declines an invitation.
func (c *Client) Decline(ctx context.Context, session, invID string) error {
	return c.call(ctx, session, http.MethodPost, "/v1/me/invitations/"+url.PathEscape(invID)+"/decline", nil, "", nil)
}

// Members lists an account's members, owners first.
func (c *Client) Members(ctx context.Context, session, accountID string) ([]Member, error) {
	var out struct {
		Members []Member `json:"members"`
	}
	return out.Members, c.call(ctx, session, http.MethodGet, "/v1/accounts/"+url.PathEscape(accountID)+"/members", nil, "", &out)
}

// SetRole changes a member's role.
func (c *Client) SetRole(ctx context.Context, session, accountID, userID, role string) error {
	return c.call(ctx, session, http.MethodPatch, "/v1/accounts/"+url.PathEscape(accountID)+"/members/"+url.PathEscape(userID),
		map[string]string{"role": role}, "", nil)
}

// RemoveMember removes a member from an account (their keys go with them).
func (c *Client) RemoveMember(ctx context.Context, session, accountID, userID string) error {
	return c.call(ctx, session, http.MethodDelete, "/v1/accounts/"+url.PathEscape(accountID)+"/members/"+url.PathEscape(userID), nil, "", nil)
}

// Service is a service principal of an account: an identity for a machine,
// which keys can act as.
type Service struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt int64  `json:"created_at"`
}

// CreateService makes a service principal in an org account.
func (c *Client) CreateService(ctx context.Context, session, accountID, name, idem string) (*Service, error) {
	var sv Service
	return &sv, c.call(ctx, session, http.MethodPost, "/v1/accounts/"+url.PathEscape(accountID)+"/services", map[string]string{"name": name}, idem, &sv)
}

// Services lists an account's service principals.
func (c *Client) Services(ctx context.Context, session, accountID string) ([]Service, error) {
	var out struct {
		Services []Service `json:"services"`
	}
	return out.Services, c.call(ctx, session, http.MethodGet, "/v1/accounts/"+url.PathEscape(accountID)+"/services", nil, "", &out)
}
