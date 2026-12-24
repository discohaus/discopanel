package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Timeout for outbound OIDC provider HTTP requests
const oidcHTTPTimeout = 15 * time.Second

// Retry backoff bounds for OIDC provider discovery
const (
	oidcRetryInitialDelay = 5 * time.Second
	oidcRetryMaxDelay     = 5 * time.Minute
)

type OIDCHandler struct {
	manager    *Manager
	store      *db.Store
	config     *config.OIDCConfig
	httpClient *http.Client
	log        *logger.Logger

	// Ensures only one discovery attempt runs at once
	discoverMu sync.Mutex

	// Protects provider, verifier, and OAuth2 config after discovery
	mu           sync.RWMutex
	provider     *oidc.Provider
	verifier     *oidc.IDTokenVerifier
	oauth2Config *oauth2.Config

	stop     chan struct{}
	stopOnce sync.Once
}

// Creates OIDC handler and starts provider discovery
func NewOIDCHandler(manager *Manager, store *db.Store, cfg *config.OIDCConfig, log *logger.Logger) *OIDCHandler {
	h := &OIDCHandler{
		manager:    manager,
		store:      store,
		config:     cfg,
		httpClient: &http.Client{Timeout: oidcHTTPTimeout},
		log:        log,
		stop:       make(chan struct{}),
	}
	if !cfg.Enabled {
		return h
	}

	if cfg.SkipTLSVerify {
		h.httpClient.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
		log.Warn("OIDC: TLS verification disabled")
	}

	if err := h.EnsureProvider(context.Background()); err != nil {
		log.Warn("OIDC: provider discovery failed, retrying in background: %v", err)
		go h.retryLoop()
	}
	return h
}

// Reports whether OIDC authentication is enabled
func (h *OIDCHandler) IsEnabled() bool {
	return h.config.Enabled
}

// Reports whether OIDC provider discovery succeeded
func (h *OIDCHandler) Ready() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.provider != nil
}

// Ensures OIDC provider is initialized before handling auth
func (h *OIDCHandler) EnsureProvider(ctx context.Context) error {
	if h.Ready() {
		return nil
	}
	h.discoverMu.Lock()
	defer h.discoverMu.Unlock()
	if h.Ready() {
		return nil
	}
	return h.discover(ctx)
}

// Discovers OIDC provider endpoints and configures OAuth2 client
func (h *OIDCHandler) discover(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(h.clientCtx(ctx), oidcHTTPTimeout)
	defer cancel()
	provider, err := oidc.NewProvider(ctx, h.config.IssuerURI)
	if err != nil {
		return err
	}

	scopes := h.config.Scopes
	if len(scopes) == 0 {
		scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.provider = provider
	h.verifier = provider.Verifier(&oidc.Config{ClientID: h.config.ClientID})
	h.oauth2Config = &oauth2.Config{
		ClientID:     h.config.ClientID,
		ClientSecret: h.config.ClientSecret,
		RedirectURL:  h.config.RedirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       scopes,
	}
	h.log.Info("OIDC: provider %s ready", h.config.IssuerURI)
	return nil
}

// Retries provider discovery with exponential backoff until ready
func (h *OIDCHandler) retryLoop() {
	delay := oidcRetryInitialDelay
	for {
		select {
		case <-h.stop:
			return
		case <-time.After(delay):
		}
		err := h.EnsureProvider(context.Background())
		if err == nil {
			return
		}
		delay = min(delay*2, oidcRetryMaxDelay)
		h.log.Warn("OIDC: provider discovery failed, next retry in %s: %v", delay, err)
	}
}

// Stops background provider discovery retries
func (h *OIDCHandler) Stop() {
	h.stopOnce.Do(func() { close(h.stop) })
}

// Attaches configured HTTP client to OIDC context
func (h *OIDCHandler) clientCtx(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, h.httpClient)
}

// Returns current provider, verifier, and OAuth2 config
func (h *OIDCHandler) client() (*oidc.Provider, *oidc.IDTokenVerifier, *oauth2.Config) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.provider, h.verifier, h.oauth2Config
}

func (h *OIDCHandler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if !h.IsEnabled() {
		http.Error(w, "OIDC is not enabled", http.StatusBadRequest)
		return
	}
	if err := h.EnsureProvider(r.Context()); err != nil {
		h.log.Error("OIDC: identity provider %s unavailable: %v", h.config.IssuerURI, err)
		http.Redirect(w, r, "/login?error=provider_unavailable", http.StatusFound)
		return
	}
	_, _, oauth2Config := h.client()

	state, err := generateState()
	if err != nil {
		http.Error(w, "Failed to generate state", http.StatusInternalServerError)
		return
	}
	nonce, err := generateState()
	if err != nil {
		http.Error(w, "Failed to generate nonce", http.StatusInternalServerError)
		return
	}
	verifier := oauth2.GenerateVerifier()
	secure := isHTTPSRequest(r)

	setOIDCCookie(w, "oidc_state", state, 300, secure)
	setOIDCCookie(w, "oidc_pkce", verifier, 300, secure)
	setOIDCCookie(w, "oidc_nonce", nonce, 300, secure)

	authURL := oauth2Config.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce))
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (h *OIDCHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	if !h.IsEnabled() {
		http.Error(w, "OIDC is not enabled", http.StatusBadRequest)
		return
	}
	if err := h.EnsureProvider(r.Context()); err != nil {
		h.log.Error("OIDC: identity provider %s unavailable: %v", h.config.IssuerURI, err)
		http.Redirect(w, r, "/login?error=provider_unavailable", http.StatusFound)
		return
	}
	provider, verifier, oauth2Config := h.client()

	secure := isHTTPSRequest(r)
	stateCookie, stateErr := r.Cookie("oidc_state")
	pkceCookie, pkceErr := r.Cookie("oidc_pkce")
	nonceCookie, nonceErr := r.Cookie("oidc_nonce")

	// Clear one-time auth cookies immediately to prevent replay
	setOIDCCookie(w, "oidc_state", "", -1, secure)
	setOIDCCookie(w, "oidc_pkce", "", -1, secure)
	setOIDCCookie(w, "oidc_nonce", "", -1, secure)

	queryState := r.URL.Query().Get("state")
	if stateErr != nil || stateCookie.Value == "" || subtle.ConstantTimeCompare([]byte(stateCookie.Value), []byte(queryState)) != 1 {
		http.Error(w, "Invalid state parameter", http.StatusBadRequest)
		return
	}
	if pkceErr != nil || pkceCookie.Value == "" || nonceErr != nil || nonceCookie.Value == "" {
		http.Error(w, "Missing OIDC session cookies", http.StatusBadRequest)
		return
	}

	ctx := h.clientCtx(r.Context())
	oauth2Token, err := oauth2Config.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(pkceCookie.Value))
	if err != nil {
		h.log.Error("OIDC: failed to exchange code for token: %v", err)
		http.Error(w, "Failed to exchange code for token", http.StatusInternalServerError)
		return
	}

	rawIDToken, ok := oauth2Token.Extra("id_token").(string)
	if !ok {
		h.log.Error("OIDC: no id_token in token response")
		http.Error(w, "No id_token in response", http.StatusInternalServerError)
		return
	}

	idToken, err := verifier.Verify(ctx, rawIDToken)
	if err != nil {
		h.log.Error("OIDC: failed to verify ID token: %v", err)
		http.Error(w, "Failed to verify ID token", http.StatusInternalServerError)
		return
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(nonceCookie.Value)) != 1 {
		h.log.Error("OIDC: ID token nonce mismatch")
		http.Error(w, "Invalid ID token nonce", http.StatusBadRequest)
		return
	}

	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		h.log.Error("OIDC: failed to parse claims: %v", err)
		http.Error(w, "Failed to parse claims", http.StatusInternalServerError)
		return
	}

	// Merge UserInfo claims since some providers put groups there
	tokenSource := oauth2Config.TokenSource(ctx, oauth2Token)
	userInfo, err := provider.UserInfo(ctx, tokenSource)
	if err == nil {
		var uiClaims map[string]any
		if err := userInfo.Claims(&uiClaims); err == nil {
			for k, v := range uiClaims {
				if _, exists := claims[k]; !exists {
					claims[k] = v
				}
			}
		}
	}

	if h.config.ExtraClaimsURL != "" {
		extra, err := h.fetchExtraClaims(ctx, oauth2Token.AccessToken)
		if err != nil {
			h.log.Error("OIDC: extra claims request failed (%s): %v", h.config.ExtraClaimsURL, err)
			http.Redirect(w, r, "/login?error=membership_check_failed", http.StatusFound)
			return
		}
		maps.Copy(claims, extra)
	}

	if h.config.RequiredClaim != "" && len(h.config.RequiredValues) > 0 {
		if !h.checkRequiredClaim(claims) {
			h.log.Warn("OIDC: login rejected - required claim %q not satisfied", h.config.RequiredClaim)
			http.Redirect(w, r, "/login?error=access_denied", http.StatusFound)
			return
		}
	}

	sub := idToken.Subject
	email, _ := claims["email"].(string)
	username, _ := claims["preferred_username"].(string)
	if username == "" {
		username, _ = claims["name"].(string)
	}
	if username == "" {
		username = email
	}
	if username == "" {
		username = sub
	}

	// Resolve roles before creating user to avoid orphaned accounts
	resolvedRoles := h.resolveClaimRoles(claims)
	if len(resolvedRoles) == 0 && h.config.RejectUnmapped {
		h.log.Warn("OIDC: login rejected - no mapped roles for user %s", username)
		http.Redirect(w, r, "/login?error=no_mapped_roles", http.StatusFound)
		return
	}

	user, err := h.findOrCreateOIDCUser(ctx, sub, username, email)
	if err != nil {
		h.log.Error("OIDC: failed to find or create user (sub=%s, username=%s): %v", sub, username, err)
		http.Error(w, "Failed to authenticate user", http.StatusInternalServerError)
		return
	}

	// Sync OIDC-sourced roles and remove revoked ones
	claimRoles := make(map[string]bool, len(resolvedRoles))
	for _, roleName := range resolvedRoles {
		claimRoles[roleName] = true
		_ = h.store.AssignRole(ctx, user.Id, roleName, v1.RoleSource_ROLE_SOURCE_OIDC)
	}
	var oidcAssigned []*v1.UserRole
	if err := h.store.DB().WithContext(ctx).Where("user_id = ? AND source = ?", user.Id, v1.RoleSource_ROLE_SOURCE_OIDC).Find(&oidcAssigned).Error; err == nil {
		for _, ur := range oidcAssigned {
			if !claimRoles[ur.RoleName] {
				_ = h.store.UnassignRole(ctx, user.Id, ur.RoleName)
			}
		}
	}

	roleNames, err := h.store.GetUserRoleNames(ctx, user.Id)
	if err != nil {
		roleNames = []string{}
	}

	expiresAt := time.Now().Add(h.manager.SessionTTL())
	token, err := h.manager.generateJWT(user.Id, user.Username, roleNames, expiresAt)
	if err != nil {
		h.log.Error("OIDC: failed to generate JWT: %v", err)
		http.Error(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}

	session := &v1.Session{
		Id:        uuid.New().String(),
		UserId:    user.Id,
		Token:     token,
		ExpiresAt: timestamppb.New(expiresAt),
	}
	if err := h.store.CreateSession(ctx, session); err != nil {
		h.log.Error("OIDC: failed to create session: %v", err)
		http.Error(w, "Failed to create session", http.StatusInternalServerError)
		return
	}

	h.log.Info("OIDC: user %s authenticated successfully", user.Username)

	// Pass token in URL fragment to avoid server logs
	http.Redirect(w, r, fmt.Sprintf("/login#token=%s", url.QueryEscape(token)), http.StatusFound)
}

// Finds or creates an OIDC user by subject
func (h *OIDCHandler) findOrCreateOIDCUser(ctx context.Context, sub, username, email string) (*v1.User, error) {
	if user, err := h.store.GetUserByOIDCSubject(ctx, sub); err == nil {
		if !user.IsActive {
			return nil, ErrUserNotActive
		}
		if email != "" {
			user.Email = &email
		}
		user.LastLogin = timestamppb.Now()
		_ = h.store.UpdateUser(ctx, user)
		return user, nil
	}

	var emailPtr *string
	if email != "" {
		emailPtr = &email
	}
	user := &v1.User{
		Id:           uuid.New().String(),
		Username:     username,
		Email:        emailPtr,
		AuthProvider: v1.AuthProvider_AUTH_PROVIDER_OIDC,
		IsActive:     true,
		OidcSubject:  sub,
		OidcIssuer:   h.config.IssuerURI,
	}
	if err := h.store.CreateUser(ctx, user); err != nil {
		return nil, fmt.Errorf("failed to create OIDC user: %w", err)
	}

	// Assign default roles as local so sync preserves them
	defaultRoles, _ := h.store.GetDefaultRoles(ctx)
	for _, role := range defaultRoles {
		_ = h.store.AssignRole(ctx, user.Id, role.Name, v1.RoleSource_ROLE_SOURCE_LOCAL)
	}

	h.log.Info("OIDC: created new user %s", user.Username)
	return user, nil
}

// Maps OIDC token role claims to local role names
func (h *OIDCHandler) resolveClaimRoles(claims map[string]any) []string {
	if h.config.RoleClaim == "" {
		return nil
	}

	var claimValues []string
	claimValue, ok := claims[h.config.RoleClaim]
	if !ok {
		h.log.Warn("OIDC: role claim %q not found in token claims", h.config.RoleClaim)
		return nil
	}
	switch v := claimValue.(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				claimValues = append(claimValues, s)
			}
		}
	case string:
		var arr []string
		if err := json.Unmarshal([]byte(v), &arr); err == nil {
			claimValues = arr
		} else {
			claimValues = []string{v}
		}
	}

	var resolvedRoles []string
	if len(h.config.RoleMapping) > 0 {
		for _, claimVal := range claimValues {
			for mapKey, localRole := range h.config.RoleMapping {
				if strings.EqualFold(claimVal, mapKey) {
					resolvedRoles = append(resolvedRoles, localRole)
					break
				}
			}
		}
	} else if !h.config.RejectUnmapped {
		// Use raw claim values when no mapping is configured
		resolvedRoles = claimValues
	}

	return resolvedRoles
}

// Fetches additional claims from configured URL
func (h *OIDCHandler) fetchExtraClaims(ctx context.Context, accessToken string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", h.config.ExtraClaimsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := h.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if !gjson.ValidBytes(body) {
		return nil, fmt.Errorf("response is not valid JSON")
	}

	name := h.config.ExtraClaimsName
	if name == "" {
		name = "extra"
	}

	// Use entire response when no key path is set
	if h.config.ExtraClaimsKey == "" {
		var parsed any
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("failed to parse response: %w", err)
		}
		return map[string]any{name: parsed}, nil
	}

	result := gjson.GetBytes(body, h.config.ExtraClaimsKey)
	if !result.Exists() {
		return nil, fmt.Errorf("key %q not found in response", h.config.ExtraClaimsKey)
	}

	return map[string]any{name: gjsonToAny(result)}, nil
}

// Converts gjson result into native Go values
func gjsonToAny(r gjson.Result) any {
	if r.IsArray() {
		var out []any
		r.ForEach(func(_, v gjson.Result) bool {
			out = append(out, gjsonToAny(v))
			return true
		})
		return out
	}
	if r.IsObject() {
		out := map[string]any{}
		r.ForEach(func(k, v gjson.Result) bool {
			out[k.String()] = gjsonToAny(v)
			return true
		})
		return out
	}
	return r.Value()
}

// Checks whether claims contain any required value
func (h *OIDCHandler) checkRequiredClaim(claims map[string]any) bool {
	value, ok := claims[h.config.RequiredClaim]
	if !ok {
		return false
	}

	required := make(map[string]bool, len(h.config.RequiredValues))
	for _, v := range h.config.RequiredValues {
		required[v] = true
	}

	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if required[fmt.Sprint(item)] {
				return true
			}
		}
	case []string:
		for _, item := range v {
			if required[item] {
				return true
			}
		}
	case string:
		return required[v]
	default:
		return required[fmt.Sprint(v)]
	}

	return false
}

// Reports whether the incoming HTTP request arrived over HTTPS
func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// Writes a short-lived HttpOnly cookie for the OIDC flow
func setOIDCCookie(w http.ResponseWriter, name, value string, maxAge int, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func generateState() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}
