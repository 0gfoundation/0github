package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/helper"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
	"github.com/0gfoundation/0github/internal/store"
)

// Gateway is a client of a gateway, signing with key (nil: reads only).
type Gateway struct {
	base *url.URL
	http *http.Client
	key  *ecdsa.PrivateKey
	Now  func() time.Time
}

// NewGateway is a client of the gateway at base: https, or http for a
// loopback host alone.
func NewGateway(base string, key *ecdsa.PrivateKey) (*Gateway, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("gateway %q is not a URL", base)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
		return nil, fmt.Errorf("gateway %q: want https://, or http:// for a loopback host", base)
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	return &Gateway{base: u, http: &http.Client{Timeout: 30 * time.Minute}, key: key}, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func (g *Gateway) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// StatusError is a gateway's refusal.
type StatusError struct {
	Status int
	Msg    string
}

func (e *StatusError) Error() string { return fmt.Sprintf("gateway: %d: %s", e.Status, e.Msg) }

// do sends a request, signed when sign is set (a GET is signed when the
// client has a key, so members read private repositories). out receives a
// JSON answer, or w the raw bytes.
func (g *Gateway) do(ctx context.Context, method, path string, body io.Reader, bodySHA256 string, sign bool, out any, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, method, g.base.String()+path, body)
	if err != nil {
		return err
	}
	if method == http.MethodGet && g.key != nil {
		sign, bodySHA256 = true, emptySHA
	}
	if sign {
		if g.key == nil {
			return errors.New("a key is needed to write: set GIT_0G_KEY_FILE or zerog.keyFile")
		}
		auth, err := AuthHeader(g.key, method, g.base.Path+path, g.now(), bodySHA256)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", auth)
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e ErrorResponse
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(b, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(b))
		}
		return &StatusError{Status: resp.StatusCode, Msg: e.Error}
	}
	if w != nil {
		_, err = io.Copy(w, resp.Body)
		return err
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (g *Gateway) get(ctx context.Context, path string, out any) error {
	return g.do(ctx, http.MethodGet, path, nil, "", false, out, nil)
}

func (g *Gateway) postJSON(ctx context.Context, path string, v any) error {
	return g.post(ctx, path, v, nil)
}

// post sends v signed and decodes the answer into out (nil: ignored).
func (g *Gateway) post(ctx context.Context, path string, v, out any) error {
	var b []byte
	if v != nil {
		var err error
		if b, err = json.Marshal(v); err != nil {
			return err
		}
	}
	sum := sha256.Sum256(b)
	return g.do(ctx, http.MethodPost, path, bytes.NewReader(b), hex.EncodeToString(sum[:]), true, out, nil)
}

// SetupMaintenance gives the gateway a maintenance key for an organization:
// a key it registers for principal with mgmtKey, then forgets mgmtKey. The
// client's key is an owner's wallet.
func (g *Gateway) SetupMaintenance(ctx context.Context, orgName, principal, mgmtKey string) (*org.Maint, error) {
	var mt org.Maint
	err := g.post(ctx, "/v1/orgs/"+orgName+"/maintenance", MaintenanceRequest{Principal: principal, MgmtKey: mgmtKey}, &mt)
	return &mt, err
}

// Info describes the gateway.
func (g *Gateway) Info(ctx context.Context) (*Info, error) {
	var i Info
	return &i, g.get(ctx, "/v1/info", &i)
}

// Org reads an organization.
func (g *Gateway) Org(ctx context.Context, name string) (*OrgResponse, error) {
	var o OrgResponse
	return &o, g.get(ctx, "/v1/orgs/"+name, &o)
}

// CreateOrg registers an organization; the client's key is the owner's
// wallet.
func (g *Gateway) CreateOrg(ctx context.Context, req CreateOrgRequest) error {
	return g.postJSON(ctx, "/v1/orgs", req)
}

// SetOrgMember adds, changes or (role "none") removes a member.
func (g *Gateway) SetOrgMember(ctx context.Context, orgName, wallet, role string) error {
	return g.postJSON(ctx, "/v1/orgs/"+orgName+"/members", MemberRequest{Address: wallet, Role: role})
}

// LinkKey links a storage key; the client's key is the member's wallet.
func (g *Gateway) LinkKey(ctx context.Context, l Link) error {
	return g.postJSON(ctx, "/v1/orgs/"+l.Org+"/keys", l)
}

// MakeLink makes a Link of storageKey to wallet for an organization; admin
// is the storage key's stream calls, which sign its standing proof.
func MakeLink(orgName string, wallet, storageKey *ecdsa.PrivateKey, admin store.Admin, now time.Time) (Link, error) {
	l := Link{Org: orgName, Wallet: crypto.PubkeyToAddress(wallet.PublicKey).Hex(),
		Key: crypto.PubkeyToAddress(storageKey.PublicKey).Hex(), Time: now.Unix()}
	msg := LinkMessage(l.Org, l.Wallet, l.Key, l.Time)
	var err error
	if l.KeySig, err = repo.SignText(storageKey, msg); err != nil {
		return l, err
	}
	if l.WalletSig, err = repo.SignText(wallet, msg); err != nil {
		return l, err
	}
	l.Standing, err = admin.Prove()
	return l, err
}

// Client is one repository through a gateway. It implements helper.Remote.
type Client struct {
	*Gateway
	name string
	// Uploads stores packs as the client's storage key, into the
	// organization's account; nil allows no push carrying a pack.
	Uploads store.Blobs

	state *RepoState // as last loaded
}

var _ helper.Remote = (*Client)(nil)

// NewClient is a client of repository name (<org>/<name>) at the gateway at
// base. key is the caller's storage key of the organization's account: it
// signs, and with uploads, stores packs. Nil allows reads only.
func NewClient(base string, key *ecdsa.PrivateKey, name string, uploads store.Blobs) (*Client, error) {
	o, n, ok := strings.Cut(name, "/")
	// Names made before the stricter rule (#57) stay reachable: the
	// gateway decides what it accepts for new ones.
	if !ok || !org.LookupName(o) || !org.LookupName(n) {
		return nil, fmt.Errorf("repository %q: a gateway names repositories <org>/<name>", name)
	}
	g, err := NewGateway(base, key)
	if err != nil {
		return nil, err
	}
	return &Client{Gateway: g, name: name, Uploads: uploads}, nil
}

func (c *Client) Name() string { return c.name }

func (c *Client) repoPath(suffix string) string { return "/v1/repos/" + c.name + suffix }

// Load reads the repository's state. A repository the gateway does not
// know (or hides: a private one, from a non-member) is empty: that is what
// a clone or first push of it sees.
func (c *Client) Load(ctx context.Context) (*repo.State, error) {
	var st RepoState
	err := c.get(ctx, c.repoPath(""), &st)
	if se, ok := err.(*StatusError); ok && se.Status == http.StatusNotFound {
		c.state = nil
		return &repo.State{Refs: map[string]repo.RefEntry{}}, nil
	}
	if err != nil {
		return nil, err
	}
	if st.Refs == nil {
		st.Refs = map[string]repo.RefEntry{}
	}
	c.state = &st
	return &st.State, nil
}

func hasLease(updates []repo.RefUpdate) bool {
	for _, u := range updates {
		if u.Lease {
			return true
		}
	}
	return false
}

// GetPack downloads a pack: a private repository's opened by the gateway,
// for a member.
func (c *Client) GetPack(ctx context.Context, id string, w io.Writer) error {
	return c.do(ctx, http.MethodGet, c.repoPath("/packs/"+id), nil, "", false, nil, w)
}

// Create creates the repository, owned by the caller: "public" or
// "private".
func (c *Client) Create(ctx context.Context, visibility string) error {
	return c.postJSON(ctx, c.repoPath(""), CreateRepoRequest{Visibility: visibility})
}

// SetRole gives addr a role: "none", "writer" or "admin".
func (c *Client) SetRole(ctx context.Context, addr, role string) error {
	return c.postJSON(ctx, c.repoPath("/members"), MemberRequest{Address: addr, Role: role})
}

// Protect protects or unprotects a ref, or a prefix ending in "*".
func (c *Client) Protect(ctx context.Context, ref string, on bool) error {
	return c.postJSON(ctx, c.repoPath("/protect"), ProtectRequest{Ref: ref, Protected: on})
}

// Repack asks the gateway to repack the repository: done with the
// organization's maintenance key, or prepared for the caller to store.
func (c *Client) Repack(ctx context.Context, prune bool) (*RepackResponse, error) {
	var r RepackResponse
	return &r, c.post(ctx, c.repoPath("/repack"), RepackRequest{Prune: prune}, &r)
}

// AdminRepack repacks with the caller's own storage key when the
// organization gave the gateway none: the gateway builds (and seals) the
// merged pack, the client stores it in the organization's account and
// commits it, then, with sweep, deletes the packs that are due and has them
// forgotten (without, it deletes nothing). log receives progress.
func (c *Client) AdminRepack(ctx context.Context, prune, sweep bool, log io.Writer) (*RepackResponse, error) {
	r, err := c.Repack(ctx, prune)
	if err != nil {
		return nil, err
	}
	claims := *r // what is due, as claimed for this cleanup
	// From here the repack is committed (or was not needed): what fails is
	// the cleanup, reported with the result, not instead of it (#51).
	var problems []string
	if r.Prepared != nil {
		if r, err = c.storePrepared(ctx, r.Prepared, sweep, log); err != nil {
			return nil, err
		}
		claims = *r
	} else if sweep {
		// The gateway stored and committed the merged pack itself (its
		// maintenance key): listing what is due is cleanup already.
		if d, err := c.Due(ctx); err != nil {
			problems = append(problems, fmt.Sprintf("list what is due: %v", err))
		} else {
			claims = *d
		}
	}
	r.Due, r.Claim, r.DeleteWithin, r.Pending = nil, "", 0, nil
	if r.CleanupError != "" {
		problems = append(problems, r.CleanupError)
	}
	if sweep && c.Uploads != nil && len(claims.Due) > 0 {
		// Each delete starts while the claim is young: one started
		// later could land after another cleanup took the claim over
		// and the same content was pushed again (#15).
		var deadline time.Time
		if claims.DeleteWithin > 0 {
			deadline = time.Now().Add(time.Duration(claims.DeleteWithin) * time.Second)
		}
		var deleted []string
		for i, d := range claims.Due {
			if !deadline.IsZero() && time.Now().After(deadline) {
				problems = append(problems, fmt.Sprintf("%d pack(s) left for a later cleanup: their claim is too old to delete on", len(claims.Due)-i))
				break
			}
			if err := c.Uploads.Delete(ctx, d); err != nil && !errors.Is(err, store.ErrNotFound) {
				problems = append(problems, fmt.Sprintf("delete %.12s: %v (it stays claimed: a cleanup after the grace period retries it)", d, err))
				continue
			}
			deleted = append(deleted, d)
		}
		if len(deleted) > 0 {
			if err := c.postJSON(ctx, c.repoPath("/forget"), ForgetRequest{IDs: deleted, Claim: claims.Claim}); err != nil {
				problems = append(problems, fmt.Sprintf("forget the %d deleted pack(s): %v", len(deleted), err))
			} else {
				fmt.Fprintf(log, "repack %s: deleted %d replaced or orphaned pack(s)\n", c.name, len(deleted))
			}
		}
	}
	if sweep && len(claims.Pending) > 0 {
		// Not done, and not this cleanup's to do yet: say so, rather
		// than answer a cleanup that left them as complete (#51).
		problems = append(problems, fmt.Sprintf("%d pack(s) due are claimed by an earlier cleanup that has not finished: a cleanup after the grace period takes them over", len(claims.Pending)))
	}
	if len(problems) > 0 {
		return r, &CleanupError{Problems: problems}
	}
	return r, nil
}

// CleanupError is an admin repack that was committed (or not needed), whose
// cleanup of replaced packs then failed in part: the result is returned
// beside it. Nothing is lost; the next maintenance or repack retries.
type CleanupError struct{ Problems []string }

func (e *CleanupError) Error() string {
	return "the repack is done, but cleaning up after it failed (a later repack retries): " + strings.Join(e.Problems, "; ")
}

// storePrepared stores a prepared merged pack with the caller's key and
// commits it.
func (c *Client) storePrepared(ctx context.Context, p *Prepared, sweep bool, log io.Writer) (*RepackResponse, error) {
	if c.Uploads == nil {
		return nil, errors.New("no store to upload the merged pack to")
	}
	f, err := os.CreateTemp("", "0g-merged-*.pack")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	err = c.do(ctx, http.MethodGet, c.repoPath("/repack/"+p.ID), nil, "", false, nil, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(log, "repack %s: storing the merged pack (%d bytes) with your key\n", c.name, p.Size)
	id, err := c.Uploads.Put(ctx, f.Name())
	if err != nil {
		return nil, err
	}
	if id != p.ID {
		c.Uploads.Delete(ctx, id)
		return nil, fmt.Errorf("the merged pack stored as %s, not the prepared %s", id, p.ID)
	}
	var done RepackResponse
	return &done, c.post(ctx, c.repoPath("/repack/"+id), CommitRequest{NoSweep: !sweep}, &done)
}

// Due lists the repository's packs due for deletion, claimed for the
// caller to delete (RepackResponse.Claim).
func (c *Client) Due(ctx context.Context) (*RepackResponse, error) {
	var r RepackResponse
	return &r, c.get(ctx, c.repoPath("/due"), &r)
}

// seal seals a pack for a private repository under the current content
// key, which the gateway hands out wrapped to the client's key.
func (c *Client) seal(ctx context.Context, plain string) (string, error) {
	var kr KeyResponse
	if err := c.get(ctx, c.repoPath("/key"), &kr); err != nil {
		return "", fmt.Errorf("content key: %w", err)
	}
	content, err := seal.Unwrap(c.key, kr.Wrapped)
	if err != nil {
		return "", err
	}
	key, err := seal.RepoKey(content, c.state.ID)
	if err != nil {
		return "", err
	}
	in, err := os.Open(plain)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.CreateTemp("", "0g-sealed-*.pack")
	if err != nil {
		return "", err
	}
	err = seal.Encrypt(key, kr.Epoch, in, out)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(out.Name())
		return "", err
	}
	return out.Name(), nil
}

func fileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Push uploads the pack with the client's storage key (sealed first, for a
// private repository), signs each update, and asks the gateway to record
// them. A pack the gateway then does not record is deleted again.
func (c *Client) Push(ctx context.Context, gen uint64, pack *helper.PackFile, updates []repo.RefUpdate) ([]repo.Result, *repo.PackEntry, error) {
	if c.key == nil {
		return nil, nil, errors.New("a key is needed to push: set GIT_0G_KEY_FILE or zerog.keyFile to your storage key of the organization")
	}
	req := PushRequest{Gen: gen}
	stored, storedSHA := "", ""
	// A lease goes only to a gateway that enforces it: an older one would
	// take Force alone, and rewrite whatever the ref holds (#43). Checked
	// before the upload: a push refused whole uploads nothing, which no
	// gateway would hear of to record as an orphan.
	var refused []repo.Result
	if hasLease(updates) {
		if c.state == nil {
			if _, err := c.Load(ctx); err != nil {
				return nil, nil, err
			}
		}
		if c.state == nil || !slices.Contains(c.state.Features, FeatureLease) {
			var keep []repo.RefUpdate
			for _, u := range updates {
				if u.Lease {
					refused = append(refused, repo.Result{Name: u.Name, Err: "this gateway cannot enforce --force-with-lease: update it, or push with --force"})
				} else {
					keep = append(keep, u)
				}
			}
			if updates = keep; len(updates) == 0 {
				return refused, nil, nil
			}
		}
	}
	if pack != nil {
		if c.Uploads == nil {
			return nil, nil, errors.New("no store to upload the pack to")
		}
		if c.state == nil {
			if _, err := c.Load(ctx); err != nil {
				return nil, nil, err
			}
		}
		stored, storedSHA = pack.Path, pack.SHA256
		if c.state != nil && c.state.Visibility == org.Private {
			sealed, err := c.seal(ctx, pack.Path)
			if err != nil {
				return nil, nil, err
			}
			defer os.Remove(sealed)
			if storedSHA, err = fileSHA(sealed); err != nil {
				return nil, nil, err
			}
			stored = sealed
		}
		id, err := c.Uploads.Put(ctx, stored)
		if err != nil {
			return nil, nil, fmt.Errorf("upload the pack with your storage key: %w", err)
		}
		req.Pack = id
	}
	signer := repo.NewSigner(c.key)
	for _, u := range updates {
		s, err := signer.Sign(repo.Update{Repo: c.name, Ref: u.Name, Old: u.Old, New: u.New, Pack: storedSHA, Time: c.now().Unix()})
		if err != nil {
			return nil, nil, err
		}
		req.Updates = append(req.Updates, WireUpdate{Ref: u.Name, Old: u.Old, New: u.New, Force: u.Force, Lease: u.Lease, Signed: s})
	}
	resp, err := c.pushRequest(ctx, req, stored)
	if se, ok := err.(*StatusError); ok && (se.Status == http.StatusForbidden || se.Status == http.StatusNotFound) {
		// A refusal of the whole push is every ref's: git shows it per ref.
		res := refused
		for _, u := range updates {
			res = append(res, repo.Result{Name: u.Name, Err: se.Msg})
		}
		return res, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	res := refused
	for _, r := range resp.Results {
		res = append(res, repo.Result{Name: r.Ref, Err: r.Error})
	}
	return res, resp.Pack, nil
}

// A pack the gateway did not record is left where it is: the store
// dedups identical content, so its id may be a pack another push recorded,
// in this repository or another of the organization. The gateway records
// it as an orphan, and maintenance deletes it once it is past the grace
// period and in no repository's live packs.

// pushRequest frames and sends a push, with the stored pack's bytes.
func (c *Client) pushRequest(ctx context.Context, req PushRequest, stored string) (*PushResponse, error) {
	js, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	head := binary.BigEndian.AppendUint32(nil, uint32(len(js)))
	head = append(head, js...)

	// The signature covers the whole body: hash it, then send it.
	h := sha256.New()
	h.Write(head)
	body := io.Reader(bytes.NewReader(head))
	if stored != "" {
		f, err := os.Open(stored)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if _, err := io.Copy(h, f); err != nil {
			return nil, err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		body = io.MultiReader(bytes.NewReader(head), f)
	}
	var resp PushResponse
	if err := c.do(ctx, http.MethodPost, c.repoPath("/push"), body, hex.EncodeToString(h.Sum(nil)), true, &resp, nil); err != nil {
		return nil, err
	}
	return &resp, nil
}
