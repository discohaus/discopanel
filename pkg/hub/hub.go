// Configures discohaus hub endpoints, auth, and HTTP transport
package hub

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Header carrying the install ID on hub requests
const InstallIDHeader = "x-discohaus-install"

// Authorization scheme used for hosted panel heartbeats
const TenantAuthScheme = "Tenant"

// Default hub service base URLs
const (
	DefaultSupportBase = "https://support.discohaus.app"
	DefaultIndexBase   = "https://index.discohaus.app"
)

// Default timeout for hub RPC requests
const requestTimeout = 20 * time.Second

// Returned when calling hub hosts before Configure runs
var ErrNotConfigured = errors.New("hub: install id not configured")

// Process-wide hub endpoints and credentials
type Settings struct {
	SupportBase string
	IndexBase   string
	// Route upstream requests through the index proxy
	IndexEnabled bool
	InstallID    string
	TenantToken  string
}

type state struct {
	support     *url.URL
	index       *url.URL
	indexOn     bool
	installID   string
	tenantToken string
}

var current atomic.Pointer[state]

func init() {
	current.Store(mustState(Settings{SupportBase: DefaultSupportBase, IndexBase: DefaultIndexBase}))
}

// Parses and validates an HTTP origin URL
func parseBase(name, raw string) (*url.URL, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return nil, fmt.Errorf("%s base url is empty", name)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%s base url %q: %w", name, raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s base url %q must be an http or https origin", name, raw)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("%s base url %q must not carry a query, fragment, or credentials", name, raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

func newState(s Settings) (*state, error) {
	support, err := parseBase("support", s.SupportBase)
	if err != nil {
		return nil, err
	}
	index, err := parseBase("index", s.IndexBase)
	if err != nil {
		return nil, err
	}
	if s.InstallID != "" && !ValidInstallID(s.InstallID) {
		return nil, fmt.Errorf("install id %q is not 32 lowercase hex characters", s.InstallID)
	}
	return &state{
		support:     support,
		index:       index,
		indexOn:     s.IndexEnabled,
		installID:   s.InstallID,
		tenantToken: strings.TrimSpace(s.TenantToken),
	}, nil
}

func mustState(s Settings) *state {
	st, err := newState(s)
	if err != nil {
		panic(err)
	}
	return st
}

// Validates and stores process-wide hub settings
func Configure(s Settings) error {
	st, err := newState(s)
	if err != nil {
		return err
	}
	current.Store(st)
	return nil
}

// Returns the configured support service base URL
func SupportBase() string {
	return current.Load().support.String()
}

// Returns the configured upstream index base URL
func IndexBase() string {
	return current.Load().index.String()
}

// Reports whether upstream requests route through the index
func IndexEnabled() bool {
	return current.Load().indexOn
}

// Returns the configured install ID
func InstallID() string {
	return current.Load().installID
}

// Reports whether this panel has a hosted tenant token
func Hosted() bool {
	return current.Load().tenantToken != ""
}

// Returns the support service hostname
func SupportHost() string {
	return current.Load().support.Host
}

// Returns the upstream index hostname
func IndexHost() string {
	return current.Load().index.Host
}

func (st *state) isHubHost(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := strings.ToLower(u.Host)
	return host == strings.ToLower(st.support.Host) || host == strings.ToLower(st.index.Host)
}

// Reports whether u targets a configured hub host
func IsHubURL(u *url.URL) bool {
	return current.Load().isHubHost(u)
}

type transport struct {
	base http.RoundTripper
}

// Wraps a transport to attach hub install ID headers
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{base: base}
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	st := current.Load()
	if !st.isHubHost(req.URL) {
		return t.base.RoundTrip(req)
	}
	if st.installID == "" {
		return nil, ErrNotConfigured
	}
	out := req.Clone(req.Context())
	out.Header.Set(InstallIDHeader, st.installID)
	return t.base.RoundTrip(out)
}

// Creates an HTTP client with hub install ID transport
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: Transport(nil)}
}

// Shared HTTP client for hub RPC calls
var rpcClient = NewHTTPClient(requestTimeout)
