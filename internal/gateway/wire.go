// Package gateway is 0github's HTTP gateway: the one writer of every
// organization's KV stream, which enforces permissions on users' behalf,
// and the client git-remote-0g and 0git use to reach it.
//
// The gateway uploads nothing and holds no key of any organization's
// account. Members upload packs with their own storage keys, into their
// organization's account, which owns and pays for them; the gateway checks,
// with 0G, that each pack is that account's before it records it. Its KV
// instance's principal is a writer of each organization's stream, whose
// account pays for the commits (design: docs/design/accounts-orgs-private-repos.md).
//
// API (JSON unless noted; writes are signed, see auth.go; reads of private
// repositories are signed by a member):
//
//	GET  /v1/info                              Info
//	POST /v1/orgs                              CreateOrgRequest: register an organization
//	GET  /v1/orgs/{org}                        OrgResponse
//	POST /v1/orgs/{org}/members                MemberRequest: add, change or remove a member
//	POST /v1/orgs/{org}/keys                   Link: link the caller's storage key
//	GET  /v1/repos/{org}/{name}                RepoState
//	POST /v1/repos/{org}/{name}                CreateRepoRequest
//	GET  /v1/repos/{org}/{name}/key            KeyResponse: the content key, wrapped to the caller's key
//	GET  /v1/repos/{org}/{name}/packs/{id}     a pack's bytes (opened, for a private repository)
//	POST /v1/repos/{org}/{name}/members        MemberRequest: a repository role
//	POST /v1/repos/{org}/{name}/protect        ProtectRequest
//	POST /v1/repos/{org}/{name}/push           a push (framed, below)
//	POST /v1/orgs/{org}/maintenance            MaintenanceRequest: give the gateway a maintenance key
//	POST /v1/repos/{org}/{name}/repack         RepackRequest → RepackResponse (admins)
//	GET  /v1/repos/{org}/{name}/repack/{id}    a prepared merged pack's bytes, to store
//	POST /v1/repos/{org}/{name}/repack/{id}    commit with NoSweep (also works on older gateways)
//	POST /v1/repos/{org}/{name}/repack/{id}/commit  swap in a prepared pack an admin stored
//	POST /v1/repos/{org}/{name}/due            reserve packs due for deletion (RepackResponse.Due)
//	POST /v1/repos/{org}/{name}/start-delete   permit one reserved pack's storage deletion
//	POST /v1/repos/{org}/{name}/forget         ForgetRequest: packs an admin deleted
//
// A push body is a 4-byte big-endian length, that many bytes of JSON
// (PushRequest), then the pack's bytes as uploaded, if any.
package gateway

import (
	"fmt"
	"time"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Info describes the gateway.
type Info struct {
	// Registry is the registry stream.
	Registry store.StreamID `json:"registry"`
	// Principal is the gateway's KV principal: an organization makes it a
	// writer of its stream.
	Principal string `json:"principal"`
	// Address is the gateway's key, which content keys are wrapped to.
	Address string `json:"address"`
}

// Link binds a storage key of an organization's account to a member's
// wallet. Both sign LinkMessage; the standing proof lets the gateway ask 0G
// which account and principal the key belongs to.
type Link struct {
	Org       string              `json:"org"`
	Wallet    string              `json:"wallet"`
	Key       string              `json:"key"`
	Time      int64               `json:"time"`
	KeySig    string              `json:"keySig"`
	WalletSig string              `json:"walletSig"`
	Standing  store.StandingProof `json:"standing"`
}

// LinkMessage is what a Link's two signatures cover.
func LinkMessage(orgName, wallet, key string, unix int64) string {
	return fmt.Sprintf("0github link\norg: %s\nwallet: %s\nkey: %s\ntime: %d", orgName, repo.Addr(wallet), repo.Addr(key), unix)
}

// LinkWindow is how old a Link may be.
const LinkWindow = 10 * time.Minute

// CreateOrgRequest registers an organization whose stream the caller made.
type CreateOrgRequest struct {
	Name   string         `json:"name"`
	Kind   org.Kind       `json:"kind"`
	Stream store.StreamID `json:"stream"`
	// Link is the owner's storage key: the key that created the stream.
	Link Link `json:"link"`
}

// OrgResponse describes an organization: members and private repositories
// only to members.
type OrgResponse struct {
	Org     org.Record      `json:"org"`
	Role    org.Role        `json:"role,omitempty"` // the caller's
	Members []org.MemberRec `json:"members,omitempty"`
	// Maintenance is the maintenance key the gateway holds, if any.
	Maintenance *org.Maint    `json:"maintenance,omitempty"`
	Repos       []RepoSummary `json:"repos"`
}

// RepoSummary is a repository in a listing.
type RepoSummary struct {
	Name       string `json:"name"`
	Visibility string `json:"visibility"`
	Created    int64  `json:"created"`
}

// CreateRepoRequest creates a repository.
type CreateRepoRequest struct {
	Visibility string `json:"visibility"` // public (default) or private
}

// RepoState is a repository's state with its organization's facts.
type RepoState struct {
	repo.State
	ID         string `json:"id"`
	Visibility string `json:"visibility"`
	// Epoch is the content key epoch new packs are sealed under (private).
	Epoch uint32 `json:"epoch,omitempty"`
	// Account is the organization's account: packs must be uploaded into it.
	Account string `json:"account"`
	// Features are what this gateway enforces beyond the first protocol:
	// "lease" (a forced update kept to its Old, git push
	// --force-with-lease). A client sends a lease only to a gateway that
	// lists it, since an older one would take it as a plain force.
	Features []string `json:"features,omitempty"`
}

// FeatureLease is RepoState.Features' mark of lease support.
const FeatureLease = "lease"

// KeyResponse is the current content key, wrapped to the caller's key.
type KeyResponse struct {
	Epoch   uint32 `json:"epoch"`
	Wrapped []byte `json:"wrapped"`
}

// PushRequest is a push's JSON part.
type PushRequest struct {
	// Gen is the prune generation the pusher listed at.
	Gen uint64 `json:"gen"`
	// Pack is the blob id the pusher uploaded the pack as, with the key
	// signing the request; "" when the push carries no pack.
	Pack    string       `json:"pack,omitempty"`
	Updates []WireUpdate `json:"updates"`
}

// WireUpdate is one ref of a push, with the pusher's signed statement of it.
type WireUpdate struct {
	Ref    string             `json:"ref"`
	Old    string             `json:"old,omitempty"`
	New    string             `json:"new,omitempty"`
	Force  bool               `json:"force,omitempty"`
	Lease  bool               `json:"lease,omitempty"` // with Force: only from Old (#43)
	Signed *repo.SignedUpdate `json:"signed"`
}

// PushResponse answers a push.
type PushResponse struct {
	Results []WireResult    `json:"results"`
	Pack    *repo.PackEntry `json:"pack,omitempty"` // the pack recorded, if any
}

// WireResult is one ref's outcome: Error empty on success.
type WireResult struct {
	Ref   string `json:"ref"`
	Error string `json:"error,omitempty"`
}

// MemberRequest sets an address's role: in an organization, owner, admin,
// member or none; in a repository, writer, admin or none.
type MemberRequest struct {
	Address string `json:"address"`
	Role    string `json:"role"`
}

// ProtectRequest protects or unprotects a ref (or prefix*).
type ProtectRequest struct {
	Ref       string `json:"ref"`
	Protected bool   `json:"protected"`
}

// MaintenanceRequest gives the gateway a maintenance key: Principal is a
// service principal of the organization's account, MgmtKey ("mk-…") a
// management key of it holding keys:create, which the gateway uses once to
// register a key of its own, and does not keep.
type MaintenanceRequest struct {
	Principal string `json:"principal"`
	MgmtKey   string `json:"mgmtKey"`
}

// RepackRequest asks for a repack.
type RepackRequest struct {
	// Prune drops objects no ref reaches.
	Prune bool `json:"prune,omitempty"`
}

// CommitRequest commits a prepared pack the caller stored.
type CommitRequest struct {
	// NoSweep says the caller deletes nothing afterwards: the packs due
	// are not claimed for deletion (a claim would only hold off pushes of
	// the same content, #18).
	NoSweep bool `json:"no_sweep,omitempty"`
}

// RepackResponse is a repack's outcome: done with the maintenance key
// (Merged, Pack), prepared for the caller to store (Prepared), or skipped.
// Due lists packs reserved for this cleanup. Each must be started before
// deleting its bytes, then forgotten when the deletion is confirmed.
type RepackResponse struct {
	Merged   int             `json:"merged,omitempty"`
	Pack     *repo.PackEntry `json:"pack,omitempty"`
	Skipped  string          `json:"skipped,omitempty"`
	Prepared *Prepared       `json:"prepared,omitempty"`
	Due      []string        `json:"due,omitempty"`
	// Claim names the cleanup; return it when starting or forgetting a
	// deletion.
	Claim string `json:"claim,omitempty"`
	// Pending are packs due that another cleanup claimed and has not
	// finished. Only reservations that have not started can expire.
	Pending []string `json:"pending,omitempty"`
	// CleanupError says the repack is committed, but finding or claiming
	// what is due for deletion failed (#51): nothing is lost, the next
	// maintenance or repack retries.
	CleanupError string `json:"cleanup_error,omitempty"`
}

type StartDeleteRequest struct {
	ID    string `json:"id"`
	Claim string `json:"claim"`
}

type StartDeleteResponse struct {
	Started bool `json:"started"`
}

// Prepared is a merged pack the gateway built (and sealed, for a private
// repository), for the caller to store with their own storage key and
// commit.
type Prepared struct {
	ID     string `json:"id"`
	Size   int64  `json:"size"`
	Merged int    `json:"merged"`
}

// ForgetRequest acknowledges confirmed deletes started by the same signer.
type ForgetRequest struct {
	IDs   []string `json:"ids"`
	Claim string   `json:"claim"` // RepackResponse.Claim
}

// ErrorResponse is every error's body.
type ErrorResponse struct {
	Error string `json:"error"`
}
