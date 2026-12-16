package gateway

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/0gfoundation/0github/internal/repo"
)

// A write request carries
//
//	Authorization: 0G <address> <unix seconds> <signature>
//
// where the signature is an EIP-191 personal_sign by address of
// RequestMessage: the method, the path, the time and the SHA-256 of the
// body. The gateway accepts it within Window of its own clock. A replay
// within the window repeats the same request: a push then fails its
// compare-and-swap, and the permission calls are idempotent.

// errClock is a request refused only for its time.
var errClock = errors.New("out of time")

// DefaultWindow is how far a request's time may be from the gateway's.
const DefaultWindow = 5 * time.Minute

// RequestMessage is what a request's signature covers.
func RequestMessage(method, path string, unix int64, bodySHA256 string) string {
	return fmt.Sprintf("0github request\n%s %s\n%d\n%s", method, path, unix, bodySHA256)
}

// AuthHeader signs a request.
func AuthHeader(key *ecdsa.PrivateKey, method, path string, now time.Time, bodySHA256 string) (string, error) {
	unix := now.Unix()
	sig, err := repo.SignText(key, RequestMessage(method, path, unix, bodySHA256))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("0G %s %d %s", repo.NewSigner(key).Address(), unix, sig), nil
}

// authenticate returns the address that signed r, whose body hashes to
// bodySHA256.
func authenticate(r *http.Request, bodySHA256 string, now time.Time, window time.Duration) (string, error) {
	f := strings.Fields(r.Header.Get("Authorization"))
	if len(f) != 4 || f[0] != "0G" {
		return "", fmt.Errorf("missing or malformed Authorization: want `0G <address> <unix> <signature>`")
	}
	addr := repo.Addr(f[1])
	unix, err := strconv.ParseInt(f[2], 10, 64)
	if addr == "" || err != nil {
		return "", fmt.Errorf("malformed Authorization")
	}
	if d := now.Sub(time.Unix(unix, 0)); d > window || d < -window {
		return "", fmt.Errorf("%w: request signed %v away from the gateway's clock (allowed %v)", errClock, d.Round(time.Second), window)
	}
	got, err := repo.RecoverText(RequestMessage(r.Method, r.URL.Path, unix, bodySHA256), f[3])
	if err != nil {
		return "", err
	}
	if got != addr {
		return "", fmt.Errorf("signature is %s's, not %s's", got, addr)
	}
	return addr, nil
}
