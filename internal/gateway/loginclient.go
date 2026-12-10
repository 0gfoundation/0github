package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/repo"
)

// Login pairs key with the person's web sign-in at the gateway (0git
// login): show tells them where to go and which code to check; once they
// approve, key signs its registration in the namespace's 0G account, and
// the gateway registers and links it. hint is the namespace to offer first
// ("" for their own).
func Login(ctx context.Context, base string, key *ecdsa.PrivateKey, host, hint string, show func(LoginStarted)) (*LoginDone, error) {
	g, err := NewGateway(base, nil)
	if err != nil {
		return nil, err
	}
	var st LoginStarted
	if err := g.unsigned(ctx, http.MethodPost, "/v1/login", LoginStart{
		PubKey: hex.EncodeToString(crypto.FromECDSAPub(&key.PublicKey)), Host: host, Namespace: hint}, &st); err != nil {
		return nil, err
	}
	show(st)
	every := time.Duration(max(st.Interval, 1)) * time.Second
	deadline := time.Now().Add(time.Duration(st.ExpiresIn) * time.Second)
	var ls LoginState
	for {
		if err := g.unsigned(ctx, http.MethodGet, "/v1/login/"+st.ID, nil, &ls); err != nil {
			return nil, err
		}
		if ls.State != "pending" {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("not approved within %v: run 0git login again", time.Duration(st.ExpiresIn)*time.Second)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(every):
		}
	}
	if ls.State != "approved" {
		return nil, fmt.Errorf("the login was %s on the web", ls.State)
	}
	sig, err := repo.SignText(key, account.KeyMessage(ls.Account, ls.Principal, ls.Nonce))
	if err != nil {
		return nil, err
	}
	var done LoginDone
	if err := g.unsigned(ctx, http.MethodPost, "/v1/login/"+st.ID, LoginFinish{Signature: sig}, &done); err != nil {
		// The gateway refused it (a 4xx: nothing was registered), or the
		// outcome is unknown: the answer was lost, or a proxy or 0G failed
		// on the way, after which the key may be registered and linked.
		var se *StatusError
		if errors.As(err, &se) && se.Status < 500 {
			return nil, err
		}
		return nil, &LoginUnknown{Namespace: ls.Namespace, Err: err}
	}
	return &done, nil
}

// LoginUnknown is a login whose last step may have registered and linked
// the key, though its answer did not say so: keep the key.
type LoginUnknown struct {
	Namespace string
	Err       error
}

func (e *LoginUnknown) Error() string {
	return fmt.Sprintf("the key may or may not be registered (%v)", e.Err)
}

func (e *LoginUnknown) Unwrap() error { return e.Err }

// unsigned sends v (nil: no body) without a signature.
func (g *Gateway) unsigned(ctx context.Context, method, path string, v, out any) error {
	var body *bytes.Reader
	if v != nil {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	} else {
		body = bytes.NewReader(nil)
	}
	return g.do(ctx, method, path, body, "", false, out, nil)
}
