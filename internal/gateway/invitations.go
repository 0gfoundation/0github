package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
)

// Members by 0G invitation (design §12.5). An organization's members are its
// 0G org account's: an owner or admin invites someone (by email, username or
// wallet) to the account; they accept on 0github, which joins them to the
// account, and the gateway records them, with their role, in the
// organization. Removing a member removes them from the account too, which
// revokes their keys there. Billing managers join the account only: they
// top it up, and are not 0github members.
//
//	POST /{ns}/-/invite                 invite (owner or admin)
//	POST /{ns}/-/invite/withdraw        withdraw an open invitation
//	GET  /-/invitations                 the person's open invitations
//	POST /-/invitations                 accept or decline one

// inviteeOf reads who an invitation names: an email, a wallet address, or
// a username (or 0G user id), as the account service's invitee kind.
func (s *Server) inviteeOf(ctx context.Context, v string) (kind, invitee string, err error) {
	v = strings.TrimSpace(v)
	switch {
	case strings.Contains(v, "@"):
		return "email", strings.ToLower(v), nil
	case repo.Addr(v) != "":
		return "wallet", repo.Addr(v), nil
	}
	if id := s.resolveUser(ctx, v); id != "" && repo.Addr(id) == "" {
		return "user", id, nil
	}
	return "", "", fmt.Errorf("%q is no one here: give an email address, a username or a wallet address", v)
}

// inviteRoles are the roles an invitation may give: 0github's, and the
// account's billing manager.
var inviteRoles = map[string]bool{"member": true, "admin": true, "owner": true, "billing": true}

func (s *Server) uiInvite(w http.ResponseWriter, r *http.Request, name string) {
	z, ok := s.formZG(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	who, role := r.PostFormValue("who"), r.PostFormValue("role")
	rec, err := s.orgForInvites(ctx, z, name)
	var kind, invitee string
	if err == nil && !inviteRoles[role] {
		err = fmt.Errorf("role %q: want member, admin, owner or billing", role)
	}
	if err == nil {
		kind, invitee, err = s.inviteeOf(ctx, who)
	}
	if err == nil {
		_, err = s.Accounts.Invite(ctx, z.Session, rec.Account, kind, invitee, role, r.PostFormValue("idem"))
	}
	if err != nil {
		s.logf("invite %q to %s by %s: %v", who, name, z.UserID, err)
		flash(w, "err", "Not invited: "+inviteRefused(err))
	} else {
		s.logf("invite %s %s to %s as %s by %s", kind, invitee, name, role, z.UserID)
		scheme, host := s.origin(r)
		flash(w, "ok", fmt.Sprintf("Invited %s as %s. They accept by signing in at %s://%s/-/invitations.", strings.TrimSpace(who), roleName(role), scheme, host))
	}
	http.Redirect(w, r, nsURL(name), http.StatusSeeOther)
}

func (s *Server) uiWithdraw(w http.ResponseWriter, r *http.Request, name string) {
	z, ok := s.formZG(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	rec, err := s.orgForInvites(ctx, z, name)
	if err == nil {
		err = s.Accounts.Withdraw(ctx, z.Session, rec.Account, r.PostFormValue("inv"))
	}
	if err != nil {
		flash(w, "err", "Not withdrawn: "+inviteRefused(err))
	} else {
		flash(w, "ok", "Invitation withdrawn.")
	}
	http.Redirect(w, r, nsURL(name), http.StatusSeeOther)
}

// orgForInvites is the organization name, if the person may invite to it:
// an organization (not a username) whose storage is set up, and where they
// are an owner or admin here (0G checks its own rules too).
func (s *Server) orgForInvites(ctx context.Context, z *zgSession, name string) (*org.Record, error) {
	rec, err := s.registry().Lookup(ctx, name)
	if err != nil {
		return nil, err
	}
	if rec.Kind != org.KindOrg {
		return nil, fmt.Errorf("%w: %s is a personal namespace; create an organization to work with others", repo.ErrForbidden, name)
	}
	if rec.Pending() {
		return nil, fmt.Errorf("%w: finish setting up %s first", org.ErrPending, name)
	}
	role, err := s.orgRole(ctx, rec, z.UserID)
	if err != nil {
		return nil, err
	}
	if role.Rank() < org.Admin.Rank() {
		return nil, fmt.Errorf("%w: only owners and admins invite people", repo.ErrForbidden)
	}
	return rec, nil
}

// inviteView is an open invitation as the organization page shows it.
type inviteView struct {
	account.Invitation
	Who string
}

// openInvites are an organization's open invitations, for its owners and
// admins; nil if they cannot be read.
func (s *Server) openInvites(ctx context.Context, r *http.Request, rec org.Record, role org.Role) []inviteView {
	if s.Accounts == nil || rec.Kind != org.KindOrg || rec.Pending() || role.Rank() < org.Admin.Rank() {
		return nil
	}
	z, _ := s.zgSessionOf(r)
	if z == nil {
		return nil
	}
	invs, err := s.Accounts.Invitations(ctx, z.Session, rec.Account)
	if err != nil {
		s.logf("invitations of %s: %v", rec.Name, err)
		return nil
	}
	var out []inviteView
	for _, inv := range invs {
		v := inviteView{Invitation: inv, Who: inv.Invitee}
		switch inv.InviteeKind {
		case "user":
			v.Who = s.displayName(ctx, inv.Invitee)
		case "wallet":
			v.Who = shortAddr(inv.Invitee)
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// myInvite is an invitation to the person, with the namespace its account
// backs ("" if none yet).
type myInvite struct {
	account.Invitation
	Namespace string
}

func (s *Server) myInvites(ctx context.Context, z *zgSession) ([]myInvite, error) {
	invs, err := s.Accounts.MyInvitations(ctx, z.Session)
	if err != nil {
		return nil, err
	}
	var out []myInvite
	for _, inv := range invs {
		ns, _ := s.registry().ByAccount(ctx, inv.AccountID)
		out = append(out, myInvite{Invitation: inv, Namespace: ns})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

func (s *Server) uiInvitations(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zgPage(w, r)
	if !ok {
		return
	}
	invs, err := s.myInvites(r.Context(), z)
	if err != nil {
		s.logf("invitations for %s: %v", z.UserID, err)
		flash(w, "err", "Could not read your invitations: "+zgRefused(err))
	}
	s.render(w, r, http.StatusOK, "invitations.html", page{Title: "Invitations", Data: invs})
}

// uiInvitationsPost accepts or declines an invitation. Accepted, the
// person joins the 0G account, and the gateway records them in the
// organization the account backs.
func (s *Server) uiInvitationsPost(w http.ResponseWriter, r *http.Request) {
	z, ok := s.formZG(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	id := r.PostFormValue("inv")
	invs, err := s.myInvites(ctx, z)
	var inv *myInvite
	for i := range invs {
		if invs[i].ID == id {
			inv = &invs[i]
		}
	}
	if err == nil && inv == nil {
		err = errors.New("that invitation is no longer open: it may have been withdrawn or expired")
	}
	if err != nil {
		flash(w, "err", inviteRefused(err))
		http.Redirect(w, r, "/-/invitations", http.StatusSeeOther)
		return
	}
	if r.PostFormValue("action") != "accept" {
		if err := s.Accounts.Decline(ctx, z.Session, id); err != nil {
			flash(w, "err", "Not declined: "+inviteRefused(err))
		} else {
			flash(w, "ok", "Declined.")
		}
		http.Redirect(w, r, "/-/invitations", http.StatusSeeOther)
		return
	}
	if err := s.Accounts.Accept(ctx, z.Session, id); err != nil {
		s.logf("accept %s by %s: %v", id, z.UserID, err)
		flash(w, "err", "Not joined: "+inviteRefused(err))
		http.Redirect(w, r, "/-/invitations", http.StatusSeeOther)
		return
	}
	role, err := s.syncMember(ctx, z, inv.AccountID)
	name := or(inv.Namespace, inv.AccountName)
	switch {
	case err != nil:
		s.logf("join %s by %s: %v", name, z.UserID, err)
		flash(w, "err", "You joined "+name+"'s 0G account, but 0github could not record it yet: "+userMessage(err)+" Open "+name+" to try again.")
	case role == "billing":
		flash(w, "ok", "You're now a billing manager of "+name+": you can top it up from Billing.")
		http.Redirect(w, r, "/-/account", http.StatusSeeOther)
		return
	default:
		flash(w, "ok", "Welcome to "+name+"! Run 0git login on your computer, pick "+name+", and you can push.")
	}
	if inv.Namespace != "" {
		http.Redirect(w, r, nsURL(inv.Namespace), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// syncMember records the person in the organization an account backs with
// their role in that account, as 0G answers it with their session; it
// returns the role ("" if they are not a member). Billing managers are
// not 0github members.
func (s *Server) syncMember(ctx context.Context, z *zgSession, accountID string) (string, error) {
	accts, err := s.Accounts.Accounts(ctx, z.Session)
	if err != nil {
		return "", err
	}
	var a *account.Account
	for i := range accts {
		if accts[i].ID == accountID {
			a = &accts[i]
		}
	}
	if a == nil || a.Status != "active" {
		return "", nil
	}
	ns, err := s.registry().ByAccount(ctx, accountID)
	if err != nil || ns == "" {
		return a.Role, err
	}
	rec, err := s.registry().Lookup(ctx, ns)
	if err != nil {
		return a.Role, err
	}
	role, err := org.ParseRole(a.Role)
	if err != nil || rec.Kind != org.KindOrg || rec.Pending() {
		return a.Role, nil // billing, or nothing to record
	}
	cur, err := s.orgRole(ctx, rec, z.UserID)
	if err != nil || cur == role {
		return a.Role, err
	}
	if err := s.registry().Join(ctx, *rec, z.UserID, role, s.now().Unix(), "0G"); err != nil {
		return a.Role, err
	}
	s.logf("org %s: %s joined as %s (0G account %s)", ns, z.UserID, role, accountID)
	return a.Role, nil
}

// removeFromAccount removes a member from the organization's 0G account,
// which revokes their keys there; one who never joined it is fine.
func (s *Server) removeFromAccount(ctx context.Context, z *zgSession, rec *org.Record, user string) error {
	if rec.Kind != org.KindOrg || repo.Addr(user) != "" {
		return nil
	}
	err := s.Accounts.RemoveMember(ctx, z.Session, rec.Account, user)
	if account.Code(err) == "no_such_member" {
		return nil
	}
	return err
}

// inviteRefused is why an invitation call failed, as a person reads it.
func inviteRefused(err error) string {
	switch account.Code(err) {
	case "already_member":
		return "they are already a member."
	case "already_invited":
		return "they are already invited."
	case "bad_invitee":
		return "0G does not take that email, user or wallet."
	case "bad_role":
		return "0G does not take that role."
	case "forbidden":
		return "your role does not allow that (admins invite members and billing managers; owners invite anyone)."
	case "invitation_closed", "no_such_invitation":
		return "that invitation is no longer open."
	case "last_owner":
		return "an organization keeps at least one owner."
	case "orgs_disabled":
		return "organizations are turned off at 0G."
	}
	if account.Status(err) != 0 {
		return zgRefused(err)
	}
	return userMessage(err)
}

func roleName(r string) string {
	switch r {
	case "admin":
		return "an admin"
	case "owner":
		return "an owner"
	case "billing":
		return "a billing manager"
	}
	return "a member"
}

// expiresIn is how long until a unix time, as people read it.
func expiresIn(unix int64) string {
	d := time.Until(time.Unix(unix, 0))
	switch {
	case d <= 0:
		return "expired"
	case d < time.Hour:
		return "expires within the hour"
	case d < 48*time.Hour:
		return fmt.Sprintf("expires in %d hours", int(d.Hours()))
	}
	return fmt.Sprintf("expires in %d days", int(d.Hours()/24))
}

// atZGFirst applies the member form at the organization's 0G account
// before 0github records it: removing someone removes them from the
// account (their keys there are revoked, and they cannot rejoin without a
// new invitation); a new role is set there too. With a 0G account service,
// people join by invitation only, so the form changes existing members.
func (s *Server) atZGFirst(r *http.Request, name, user, role string) error {
	if s.Accounts == nil {
		return nil
	}
	ctx := r.Context()
	z, _ := s.zgSessionOf(r)
	if z == nil {
		return errors.New("sign in with your 0G account to manage members")
	}
	rec, err := s.registry().Lookup(ctx, name)
	if err != nil {
		return err
	}
	if rec.Kind != org.KindOrg || repo.Addr(user) != "" {
		return nil
	}
	if role == "none" {
		if err := s.removeFromAccount(ctx, z, rec, user); err != nil {
			return errors.New("0G did not remove them: " + inviteRefused(err))
		}
		return nil
	}
	cur, err := s.orgRole(ctx, rec, user)
	if err != nil {
		return err
	}
	if cur == "" {
		return errors.New("they are not a member: invite them instead")
	}
	if cur == org.Role(role) {
		return nil
	}
	err = s.Accounts.SetRole(ctx, z.Session, rec.Account, user, role)
	if err != nil && account.Code(err) != "no_such_member" { // one recorded before invitations
		return errors.New("0G did not change their role: " + inviteRefused(err))
	}
	return nil
}
