package ws

import (
	"context"
	"strings"
	"time"

	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

// Tracks how a WebSocket client authenticated
type authMode int

const (
	authModeNone authMode = iota
	// System access when auth is disabled
	authModeSystem
	// Authenticated via session JWT or API token
	authModeToken
	// Unauthenticated access when anonymous mode is enabled
	authModeAnonymous
)

const revalidateTimeout = 5 * time.Second

func (c *Client) setIdentity(user *v1.User, mode authMode, token string) {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	c.user = user
	c.authenticated = user != nil
	c.authMode = mode
	c.token = token
}

func (c *Client) identity() (*v1.User, bool) {
	c.authMu.RLock()
	defer c.authMu.RUnlock()
	return c.user, c.authenticated
}

// Updates user if auth mode and token still match
func (c *Client) refreshIdentity(user *v1.User, mode authMode, token string) bool {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.authMode != mode || c.token != token {
		return false
	}
	c.user = user
	c.authenticated = user != nil
	return true
}

// Revalidates current credentials and returns false to disconnect
func (c *Client) revalidate() bool {
	c.authMu.RLock()
	mode, token, authed := c.authMode, c.token, c.authenticated
	c.authMu.RUnlock()
	if !authed {
		return true
	}

	am := c.hub.authManager
	var user *v1.User
	switch mode {
	case authModeSystem:
		if am.IsAnyAuthEnabled() {
			return c.revoke(mode, token)
		}
		user = am.SystemUser()
	case authModeAnonymous:
		if am.IsAnyAuthEnabled() && !am.IsAnonymousAccessEnabled() {
			return c.revoke(mode, token)
		}
		user = am.AnonymousUser()
	case authModeToken:
		ctx, cancel := context.WithTimeout(context.Background(), revalidateTimeout)
		defer cancel()
		var err error
		if strings.HasPrefix(token, "dp_") {
			user, err = am.ValidateApiToken(ctx, token)
		} else {
			user, err = am.ValidateSession(ctx, token)
		}
		// Keep connection open on transient validation timeout
		if ctx.Err() != nil {
			return true
		}
		if err != nil || user == nil {
			return c.revoke(mode, token)
		}
	default:
		return true
	}
	// Skip update if client logged in again
	if !c.refreshIdentity(user, mode, token) {
		return true
	}
	c.dropForbiddenSubscriptions(user)
	return true
}

// Drops subscriptions the refreshed user can no longer read
func (c *Client) dropForbiddenSubscriptions(user *v1.User) {
	allowed := func(serverID string) bool {
		ok, err := c.hub.enforcer.Enforce(user.Roles, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_READ, serverID)
		return err == nil && ok
	}
	c.subscriptionsMu.Lock()
	defer c.subscriptionsMu.Unlock()
	for id, ch := range c.subscriptions {
		if !allowed(id) {
			delete(c.subscriptions, id)
			c.hub.logStreamer.Unsubscribe(id, ch)
		}
	}
	for id := range c.metricsSubs {
		if !allowed(id) {
			delete(c.metricsSubs, id)
		}
	}
}

// Clears matching identity and returns false to close socket
func (c *Client) revoke(mode authMode, token string) bool {
	return !c.refreshIdentity(nil, mode, token)
}
