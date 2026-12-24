package config

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/docker/go-units"
	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

// Build version set via ldflags
var Version = ""

// Returns APP_VERSION env or build Version
func AppVersion() string {
	if v := os.Getenv("APP_VERSION"); v != "" {
		return v
	}
	return Version
}

type Config struct {
	Server      ServerConfig      `mapstructure:"server" json:"server"`
	Database    DatabaseConfig    `mapstructure:"database" json:"database"`
	Docker      DockerConfig      `mapstructure:"docker" json:"docker"`
	Storage     StorageConfig     `mapstructure:"storage" json:"storage"`
	Proxy       ProxyConfig       `mapstructure:"proxy" json:"proxy"`
	Module      ModuleConfig      `mapstructure:"module" json:"module"`
	Minecraft   MinecraftConfig   `mapstructure:"minecraft" json:"minecraft"`
	Logging     LoggingConfig     `mapstructure:"logging" json:"logging"`
	Upload      UploadConfig      `mapstructure:"upload" json:"upload"`
	Auth        AuthConfig        `mapstructure:"auth" json:"auth"`
	Diagnostics DiagnosticsConfig `mapstructure:"diagnostics" json:"diagnostics"`
	Telemetry   TelemetryConfig   `mapstructure:"telemetry" json:"telemetry"`
	Support     SupportConfig     `mapstructure:"support" json:"support"`
	Index       IndexConfig       `mapstructure:"index" json:"index"`
}

// Hourly heartbeat settings for discohaus hub
type TelemetryConfig struct {
	Enabled bool `mapstructure:"enabled" json:"enabled"` // Disables heartbeat and locks the UI toggle when false
}

// Support service endpoint settings
type SupportConfig struct {
	BaseURL string `mapstructure:"base_url" json:"base_url"` // Support service base URL overridden by SUPPORT_BASE_URL
}

// Upstream index proxy settings
type IndexConfig struct {
	BaseURL string `mapstructure:"base_url" json:"base_url"` // Upstream index URL overridden by DISCOHAUS_INDEX_BASE_URL
	Enabled bool   `mapstructure:"enabled" json:"enabled"`   // Route upstream requests through the index
}

// Hosted panel env overrides that take priority over config
const (
	SupportBaseEnv = "SUPPORT_BASE_URL"
	IndexBaseEnv   = "DISCOHAUS_INDEX_BASE_URL"
	TenantTokenEnv = "DISCOHAUS_TENANT_TOKEN"
)

// Default hub service base URLs
const (
	DefaultSupportBaseURL = "https://support.discohaus.app"
	DefaultIndexBaseURL   = "https://index.discohaus.app"
)

// Startup diagnostics and release check settings
type DiagnosticsConfig struct {
	RunOnStartup bool `mapstructure:"run_on_startup" json:"run_on_startup"` // Run diagnostic checks on startup
	VersionCheck bool `mapstructure:"version_check" json:"version_check"`   // Check GitHub for newer releases
}

type AuthConfig struct {
	SessionTimeout  int         `mapstructure:"session_timeout" json:"session_timeout"`
	AnonymousAccess bool        `mapstructure:"anonymous_access" json:"anonymous_access"`
	JWTSecret       string      `mapstructure:"jwt_secret" json:"jwt_secret" alias:"secret"`
	OIDC            OIDCConfig  `mapstructure:"oidc" json:"oidc"`
	Local           LocalConfig `mapstructure:"local" json:"local"`
}

type OIDCConfig struct {
	Enabled         bool              `mapstructure:"enabled" json:"enabled"`
	IssuerURI       string            `mapstructure:"issuer_uri" json:"issuer_uri"`
	ClientID        string            `mapstructure:"client_id" json:"client_id"`
	ClientSecret    string            `mapstructure:"client_secret" json:"client_secret" alias:"secret"`
	RedirectURL     string            `mapstructure:"redirect_url" json:"redirect_url"`
	Scopes          []string          `mapstructure:"scopes" json:"scopes"`
	RoleClaim       string            `mapstructure:"role_claim" json:"role_claim"`
	RoleMapping     map[string]string `mapstructure:"role_mapping" json:"role_mapping"`
	RejectUnmapped  bool              `mapstructure:"reject_unmapped" json:"reject_unmapped"`
	SkipTLSVerify   bool              `mapstructure:"skip_tls_verify" json:"skip_tls_verify"`
	ExtraClaimsURL  string            `mapstructure:"extra_claims_url" json:"extra_claims_url"`
	ExtraClaimsKey  string            `mapstructure:"extra_claims_key" json:"extra_claims_key"`
	ExtraClaimsName string            `mapstructure:"extra_claims_name" json:"extra_claims_name"`
	RequiredClaim   string            `mapstructure:"required_claim" json:"required_claim"`
	RequiredValues  []string          `mapstructure:"required_values" json:"required_values"`
}

type LocalConfig struct {
	Enabled           bool `mapstructure:"enabled" json:"enabled"`
	AllowRegistration bool `mapstructure:"allow_registration" json:"allow_registration"`
}

type ServerConfig struct {
	Port              string `mapstructure:"port" json:"port"`
	Host              string `mapstructure:"host" json:"host"`
	ReadHeaderTimeout int    `mapstructure:"read_header_timeout" json:"read_header_timeout"`
	IdleTimeout       int    `mapstructure:"idle_timeout" json:"idle_timeout"`
	UserAgent         string `mapstructure:"user_agent" json:"user_agent"`
	MemoryLimit       string `mapstructure:"memory_limit" json:"memory_limit"` // Go memory limit accepting auto, off, or byte size
}

type DockerConfig struct {
	SyncInterval int               `mapstructure:"sync_interval" json:"sync_interval"`
	Host         string            `mapstructure:"host" json:"host"`
	Version      string            `mapstructure:"version" json:"version"`
	NetworkName  string            `mapstructure:"network_name" json:"network_name"`
	RuntimeImage string            `mapstructure:"runtime_image" json:"runtime_image"` // Override for discoruntime repository
	AgentURL     string            `mapstructure:"agent_url" json:"agent_url"`         // Panel URL for runtime containers, auto-detected if empty
	DNS          string            `mapstructure:"dns" json:"dns"`
	Labels       map[string]string `mapstructure:"labels" json:"labels"`
	LogDriver    string            `mapstructure:"log_driver" json:"log_driver"`
}

type StorageConfig struct {
	DataDir   string `mapstructure:"data_dir" json:"data_dir"`
	BackupDir string `mapstructure:"backup_dir" json:"backup_dir"`
	TempDir   string `mapstructure:"temp_dir" json:"temp_dir"`
}

type ProxyConfig struct {
	Enabled              bool           `mapstructure:"enabled" json:"enabled"`
	PublicIp             string         `mapstructure:"public_ip" json:"public_ip"` // Public address for hostname suggestions
	BaseURL              string         `mapstructure:"base_url" json:"base_url"`   // Default base domain when database has none
	ListenPort           int            `mapstructure:"listen_port" json:"listen_port"`
	PortRangeMin         int            `mapstructure:"port_range_min" json:"port_range_min"`
	TrustedEdge          bool           `mapstructure:"trusted_edge" json:"trusted_edge"`                     // Trust forwarded headers from an upstream proxy
	IngressProxyProtocol bool           `mapstructure:"ingress_proxy_protocol" json:"ingress_proxy_protocol"` // Parse PROXY protocol v1/v2 on ingress listeners
	TrustedProxies       []string       `mapstructure:"trusted_proxies" json:"trusted_proxies"`               // Allowlist of IPs or CIDRs for PROXY protocol peers
	TLS                  ProxyTLSConfig `mapstructure:"tls" json:"tls"`
}

// Static TLS certificates for the proxy
type ProxyTLSConfig struct {
	Certificates []TLSCertificate `mapstructure:"certificates" json:"certificates"`
}

// Paths to a PEM certificate and key pair
type TLSCertificate struct {
	CertFile string `mapstructure:"cert_file" json:"cert_file"`
	KeyFile  string `mapstructure:"key_file" json:"key_file"`
}

type ModuleConfig struct {
	Enabled      bool `mapstructure:"enabled" json:"enabled"`
	PortRangeMin int  `mapstructure:"port_range_min" json:"port_range_min"`
	PortRangeMax int  `mapstructure:"port_range_max" json:"port_range_max"`

	// Enable the global crash doctor module
	DoctorEnabled bool `mapstructure:"doctor_enabled" json:"doctor_enabled"`
}

type DatabaseConfig struct {
	Path            string `mapstructure:"path" json:"path"`
	AutoMigrate     bool   `mapstructure:"auto_migrate" json:"auto_migrate"`
	MaxConnections  int    `mapstructure:"max_connections" json:"max_connections"`
	MaxIdleConns    int    `mapstructure:"max_idle_conns" json:"max_idle_conns"`
	ConnMaxLifetime int    `mapstructure:"conn_max_lifetime" json:"conn_max_lifetime"`
}

type MinecraftConfig struct {
	AsyncCommands []string       `mapstructure:"async_commands" json:"async_commands"`
	ResetGlobal   bool           `mapstructure:"reset_global" json:"reset_global"`
	GlobalConfig  map[string]any `mapstructure:"global_config" json:"global_config"`
}

type LoggingConfig struct {
	Enabled    bool   `mapstructure:"enabled" json:"enabled"`
	FilePath   string `mapstructure:"file_path" json:"file_path"`
	MaxSize    int    `mapstructure:"max_size" json:"max_size"`
	MaxBackups int    `mapstructure:"max_backups" json:"max_backups"`
	MaxAge     int    `mapstructure:"max_age" json:"max_age"`
	Compress   bool   `mapstructure:"compress" json:"compress"`
}

type UploadConfig struct {
	SessionTTL       int   `mapstructure:"session_ttl" json:"session_ttl"`               // Session TTL in minutes (default 240)
	DefaultChunkSize int   `mapstructure:"default_chunk_size" json:"default_chunk_size"` // Default chunk size in bytes (5MB)
	MaxChunkSize     int   `mapstructure:"max_chunk_size" json:"max_chunk_size"`         // Maximum chunk size in bytes (10MB)
	MaxUploadSize    int64 `mapstructure:"max_upload_size" json:"max_upload_size"`       // Maximum upload size in bytes (0 unlimited)
}

func Load(configPath string) (*Config, error) {
	v := viper.New()

	v.SetConfigName("config")
	v.SetConfigType("yaml")

	// Load explicit file or add directory to search path
	if configPath != "" {
		if info, err := os.Stat(configPath); err == nil && info.IsDir() {
			v.AddConfigPath(configPath)
		} else {
			v.SetConfigFile(configPath)
		}
	}
	v.AddConfigPath(".")
	v.AddConfigPath("./config")
	v.AddConfigPath("/etc/discopanel")

	setDefaults(v)

	v.SetEnvPrefix("DISCOPANEL")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	bindEnvKeys(v, reflect.TypeFor[Config](), "")
	_ = v.BindEnv("storage.data_dir", "DISCOPANEL_STORAGE_DATA_DIR", "DISCOPANEL_DATA_DIR")

	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, fmt.Errorf("error reading config file: %w", err)
		}
		// Ignore missing config file and use defaults
	}

	// Flatten nested docker.labels map into dotted keys
	flattenMapSetting(v, "docker.labels")

	// Decode config including JSON strings from env vars
	var cfg Config
	if err := v.Unmarshal(&cfg, func(dc *mapstructure.DecoderConfig) {
		dc.DecodeHook = mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeDurationHookFunc(),
			mapstructure.StringToSliceHookFunc(","),
			jsonStringToMapHook(),
		)
	}); err != nil {
		return nil, fmt.Errorf("error unmarshaling config: %w", err)
	}

	// Hub env vars override file and prefixed env
	if base := os.Getenv(SupportBaseEnv); base != "" {
		cfg.Support.BaseURL = base
	}
	// Enable index routing when index env var is set
	if base := os.Getenv(IndexBaseEnv); base != "" {
		cfg.Index.BaseURL = base
		cfg.Index.Enabled = true
	}

	if err := validateConfig(&cfg); err != nil {
		return nil, fmt.Errorf("config validation error: %w", err)
	}

	return &cfg, nil
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("server.port", "8080")
	v.SetDefault("server.host", "0.0.0.0")
	v.SetDefault("server.read_header_timeout", 15)
	v.SetDefault("server.idle_timeout", 60)
	v.SetDefault("server.user_agent", "DiscoPanel/1.0 (github.com/discohaus/discopanel)")
	v.SetDefault("server.memory_limit", MemoryLimitAuto)

	v.SetDefault("database.path", "./data/discopanel.db")
	v.SetDefault("database.auto_migrate", true)
	v.SetDefault("database.max_connections", 25)
	v.SetDefault("database.max_idle_conns", 5)
	v.SetDefault("database.conn_max_lifetime", 300)

	v.SetDefault("docker.sync_interval", 5)
	v.SetDefault("docker.host", "unix:///var/run/docker.sock")
	v.SetDefault("docker.version", "")
	v.SetDefault("docker.network_name", "discopanel-network")
	v.SetDefault("docker.runtime_image", "")
	v.SetDefault("docker.agent_url", "")
	v.SetDefault("docker.dns", "")
	v.SetDefault("docker.labels", map[string]string{})
	v.SetDefault("docker.log_driver", "") // Empty selects local on Docker or json-file on Podman

	dataDir, err := filepath.Abs("./data")
	if err != nil {
		panic("Unable to find data dir")
	}
	v.SetDefault("storage.data_dir", dataDir)
	v.SetDefault("storage.backup_dir", "./backups")
	v.SetDefault("storage.temp_dir", "./tmp")

	v.SetDefault("proxy.enabled", true)
	v.SetDefault("proxy.public_ip", "")
	v.SetDefault("proxy.base_url", "")
	v.SetDefault("proxy.listen_port", 25565)
	v.SetDefault("proxy.port_range_min", 25565)

	v.SetDefault("module.enabled", true)
	v.SetDefault("module.port_range_min", 8100)
	v.SetDefault("module.port_range_max", 8199)
	v.SetDefault("module.doctor_enabled", true)

	v.SetDefault("minecraft.async_commands", []string{"spark", "spark:spark"})
	v.SetDefault("minecraft.reset_global", false)

	v.SetDefault("logging.enabled", true)
	v.SetDefault("logging.file_path", "./data/discopanel.log")
	v.SetDefault("logging.max_size", 10) // 10 MB
	v.SetDefault("logging.max_backups", 5)
	v.SetDefault("logging.max_age", 30) // 30 days
	v.SetDefault("logging.compress", true)

	v.SetDefault("auth.session_timeout", 86400)
	v.SetDefault("auth.anonymous_access", false)
	v.SetDefault("auth.jwt_secret", "")
	v.SetDefault("auth.oidc.enabled", false)
	v.SetDefault("auth.oidc.issuer_uri", "")
	v.SetDefault("auth.oidc.client_id", "")
	v.SetDefault("auth.oidc.client_secret", "")
	v.SetDefault("auth.oidc.redirect_url", "")
	v.SetDefault("auth.oidc.scopes", []string{"openid", "profile", "email"})
	v.SetDefault("auth.oidc.role_claim", "groups")
	v.SetDefault("auth.oidc.role_mapping", map[string]string{})
	v.SetDefault("auth.oidc.reject_unmapped", false)
	v.SetDefault("auth.oidc.skip_tls_verify", false)
	v.SetDefault("auth.oidc.extra_claims_url", "")
	v.SetDefault("auth.oidc.extra_claims_key", "")
	v.SetDefault("auth.oidc.extra_claims_name", "")
	v.SetDefault("auth.oidc.required_claim", "")
	v.SetDefault("auth.oidc.required_values", []string{})
	v.SetDefault("auth.local.enabled", true)
	v.SetDefault("auth.local.allow_registration", false)

	v.SetDefault("diagnostics.run_on_startup", true)
	v.SetDefault("diagnostics.version_check", true)

	v.SetDefault("telemetry.enabled", true)
	v.SetDefault("support.base_url", DefaultSupportBaseURL)
	v.SetDefault("index.base_url", DefaultIndexBaseURL)
	v.SetDefault("index.enabled", true)

	v.SetDefault("upload.session_ttl", 240) // 4 hours in minutes
	v.SetDefault("upload.default_chunk_size", 5*1024*1024)
	v.SetDefault("upload.max_chunk_size", 10*1024*1024)
	v.SetDefault("upload.max_upload_size", 0) // Unlimited
}

func validateConfig(cfg *Config) error {
	var err error
	cfg.Database.Path, err = filepath.Abs(cfg.Database.Path)
	if err != nil {
		return fmt.Errorf("invalid database path: %w", err)
	}

	cfg.Storage.DataDir, err = filepath.Abs(cfg.Storage.DataDir)
	if err != nil {
		return fmt.Errorf("invalid data directory: %w", err)
	}

	cfg.Storage.BackupDir, err = filepath.Abs(cfg.Storage.BackupDir)
	if err != nil {
		return fmt.Errorf("invalid backup directory: %w", err)
	}

	cfg.Storage.TempDir, err = filepath.Abs(cfg.Storage.TempDir)
	if err != nil {
		return fmt.Errorf("invalid temp directory: %w", err)
	}

	// Validate memory limit syntax at startup
	if _, _, err := ParseMemoryLimit(cfg.Server.MemoryLimit); err != nil {
		return err
	}
	cfg.Server.MemoryLimit = strings.ToLower(strings.TrimSpace(cfg.Server.MemoryLimit))
	if cfg.Server.MemoryLimit == "" {
		cfg.Server.MemoryLimit = MemoryLimitAuto
	}

	if cfg.Module.PortRangeMin >= cfg.Module.PortRangeMax {
		return fmt.Errorf("module port range min must be less than max")
	}

	// Prevent zero interval from panicking tickers
	if cfg.Docker.SyncInterval < 1 {
		cfg.Docker.SyncInterval = 5
	}

	// Validate and normalize hub base URLs
	cfg.Support.BaseURL, err = normalizeOrigin("support.base_url", cfg.Support.BaseURL, DefaultSupportBaseURL)
	if err != nil {
		return err
	}
	cfg.Index.BaseURL, err = normalizeOrigin("index.base_url", cfg.Index.BaseURL, DefaultIndexBaseURL)
	if err != nil {
		return err
	}

	// Reject custom Docker labels using reserved discopanel prefix
	for k := range cfg.Docker.Labels {
		if strings.HasPrefix(k, "discopanel.") {
			return fmt.Errorf("custom docker labels cannot begin with 'discopanel.', namespace reserved for internal management, invalid key: %s", k)
		}
	}

	// Validate PROXY protocol trusted proxy allowlist
	if len(cfg.Proxy.TrustedProxies) > 0 {
		normalized, err := normalizeTrustedProxies(cfg.Proxy.TrustedProxies)
		if err != nil {
			return fmt.Errorf("proxy.trusted_proxies: %w", err)
		}
		cfg.Proxy.TrustedProxies = normalized
	}
	if cfg.Proxy.IngressProxyProtocol && len(cfg.Proxy.TrustedProxies) == 0 {
		return fmt.Errorf("proxy.trusted_proxies must not be empty when proxy.ingress_proxy_protocol is enabled")
	}

	return nil
}

// Parses and normalizes trusted proxy IPs and CIDRs
func normalizeTrustedProxies(entries []string) ([]string, error) {
	out := make([]string, 0, len(entries))
	seen := make(map[netip.Prefix]bool, len(entries))
	for _, raw := range entries {
		p, err := parseTrustedProxy(raw)
		if err != nil {
			return nil, err
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p.String())
	}
	return out, nil
}

// Parses a single trusted proxy IP or CIDR entry
func parseTrustedProxy(raw string) (netip.Prefix, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Prefix{}, fmt.Errorf("trusted proxy entry cannot be empty")
	}
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid CIDR %q: %w", raw, err)
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		return p.Masked(), nil
	}
	addr, err := netip.ParseAddr(s)
	if err != nil || addr.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("invalid IP %q", raw)
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// Supported server.memory_limit modes
const (
	MemoryLimitAuto  = "auto"
	MemoryLimitOff   = "off"
	MemoryLimitFixed = "fixed"
)

// Parses server.memory_limit into a mode and byte count
func ParseMemoryLimit(raw string) (string, int64, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "", MemoryLimitAuto:
		return MemoryLimitAuto, 0, nil
	case MemoryLimitOff:
		return MemoryLimitOff, 0, nil
	}
	size, err := units.RAMInBytes(value)
	if err != nil || size <= 0 {
		return "", 0, fmt.Errorf("server.memory_limit must be auto, off, or a size like 2GiB, got %q", raw)
	}
	return MemoryLimitFixed, size, nil
}

// Normalizes and validates an HTTP origin URL
func normalizeOrigin(key, raw, fallback string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		trimmed = fallback
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%s %q: %w", key, raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s %q must be an http or https origin", key, raw)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("%s %q must not carry a query, fragment, or credentials", key, raw)
	}
	return trimmed, nil
}

// Decodes JSON object strings into map types
func jsonStringToMapHook() mapstructure.DecodeHookFuncType {
	return func(from, to reflect.Type, data any) (any, error) {
		if from.Kind() != reflect.String || to.Kind() != reflect.Map {
			return data, nil
		}
		var m any
		if err := json.Unmarshal([]byte(data.(string)), &m); err != nil {
			return data, nil
		}
		return m, nil
	}
}

// Binds all struct keys so viper reads env-only settings
func bindEnvKeys(v *viper.Viper, t reflect.Type, prefix string) {
	for field := range t.Fields() {
		field := field
		tag := field.Tag.Get("mapstructure")
		if tag == "" || tag == "-" {
			continue
		}
		key, _, _ := strings.Cut(tag, ",")
		if prefix != "" {
			key = prefix + "." + key
		}
		if field.Type.Kind() == reflect.Struct {
			bindEnvKeys(v, field.Type, key)
			continue
		}
		_ = v.BindEnv(key)
	}
}

// Flattens a nested viper map into dotted keys
func flattenMapSetting(v *viper.Viper, key string) {
	val := v.Get(key)
	if val == nil {
		return
	}

	flat := make(map[string]string)
	switch m := val.(type) {
	case map[string]any:
		flattenMap(m, "", flat)
	case map[any]any:
		flattenAnyMap(m, "", flat)
	default:
		return
	}
	v.Set(key, flat)
}

func flattenMap(src map[string]any, prefix string, dst map[string]string) {
	for k, v := range src {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		flattenValue(key, v, dst)
	}
}

func flattenAnyMap(src map[any]any, prefix string, dst map[string]string) {
	for k, v := range src {
		if k == nil {
			continue
		}
		ks := fmt.Sprintf("%v", k)
		key := ks
		if prefix != "" {
			key = prefix + "." + ks
		}
		flattenValue(key, v, dst)
	}
}

func flattenValue(key string, v any, dst map[string]string) {
	switch val := v.(type) {
	case nil:
		dst[key] = ""
	case map[string]any:
		flattenMap(val, key, dst)
	case map[any]any:
		flattenAnyMap(val, key, dst)
	default:
		dst[key] = fmt.Sprintf("%v", val)
	}
}
