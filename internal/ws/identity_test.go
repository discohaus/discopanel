package ws

import (
	"testing"

	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

func TestRefreshIdentityYieldsToNewerLogin(t *testing.T) {
	c := &Client{}
	alice := &v1.User{Id: "a", Username: "alice", Roles: []string{"admin"}}
	bob := &v1.User{Id: "b", Username: "bob", Roles: []string{"user"}}
	c.setIdentity(alice, authModeToken, "token-a")

	// Stale recheck must not overwrite newer login
	c.setIdentity(bob, authModeToken, "token-b")
	if c.refreshIdentity(alice, authModeToken, "token-a") {
		t.Fatal("stale recheck replaced a newer login")
	}
	if user, ok := c.identity(); !ok || user.GetId() != "b" {
		t.Fatalf("identity after stale recheck: %v %v", user, ok)
	}
	// Stale revoke must not disconnect newer login
	if !c.revoke(authModeToken, "token-a") {
		t.Fatal("stale revoke asked to close a socket owned by a newer login")
	}
	if _, ok := c.identity(); !ok {
		t.Fatal("stale revoke cleared a newer login")
	}

	demoted := &v1.User{Id: "b", Username: "bob", Roles: nil}
	if !c.refreshIdentity(demoted, authModeToken, "token-b") {
		t.Fatal("current recheck was ignored")
	}
	if user, _ := c.identity(); len(user.GetRoles()) != 0 {
		t.Fatalf("role change did not reach the socket: %v", user.GetRoles())
	}
	if c.revoke(authModeToken, "token-b") {
		t.Fatal("revoke of the current login must close the socket")
	}
	if user, ok := c.identity(); ok || user != nil {
		t.Fatalf("revoked socket still has an identity: %v %v", user, ok)
	}
	// Unauthenticated sockets stay open during revalidation
	if !(&Client{}).revalidate() {
		t.Fatal("unauthenticated socket was closed by a recheck")
	}
}
