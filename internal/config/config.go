// Package config loads and validates the he-ipv6-proxy TOML configuration.
package config

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Duration is a positive time.Duration decoded from a TOML string such as "10s".
type Duration time.Duration

// UnmarshalText implements encoding.TextUnmarshaler for TOML string values.
func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", string(text), err)
	}
	if v <= 0 {
		return fmt.Errorf("duration %q must be greater than zero", string(text))
	}
	*d = Duration(v)
	return nil
}

// Std returns the value as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// ServerConfig holds the listener and client access-control settings.
type ServerConfig struct {
	Listen            string   `toml:"listen"`
	ReadHeaderTimeout Duration `toml:"read_header_timeout"`
	AllowCIDRs        []string `toml:"allow_cidrs"`
}

// NetworkConfig holds the IPv6 egress pool, target filtering, and upstream timeouts.
type NetworkConfig struct {
	IPv6Pool              string   `toml:"ipv6_pool"`
	BlockPrivate          bool     `toml:"block_private"`
	DialTimeout           Duration `toml:"dial_timeout"`
	IdleTimeout           Duration `toml:"idle_timeout"`
	ResponseHeaderTimeout Duration `toml:"response_header_timeout"`
}

// AuthConfig holds the single shared proxy credential.
type AuthConfig struct {
	Enabled bool   `toml:"enabled"`
	User    string `toml:"user"`
	Pass    string `toml:"pass"`
}

// DedupConfig holds the source-address reuse window and memory bound.
type DedupConfig struct {
	TTL           Duration `toml:"ttl"`
	SweepInterval Duration `toml:"sweep_interval"`
	MaxEntries    int      `toml:"max_entries"`
}

// LogConfig holds logging settings. Every line goes to stdout; when Dir and
// File are both non-empty the same lines are appended to <Dir>/<File>.
// Dir is resolved against the process working directory. An empty Dir or File
// turns file logging off.
type LogConfig struct {
	Level string `toml:"level"`
	Dir   string `toml:"dir"`
	File  string `toml:"file"`
}

// Path returns the log file path, or "" when file logging is disabled.
func (l LogConfig) Path() string {
	if l.Dir == "" || l.File == "" {
		return ""
	}
	return filepath.Join(l.Dir, l.File)
}

// RuntimeConfig holds process behaviour toggles.
type RuntimeConfig struct {
	SelfCheck bool `toml:"selfcheck"`
}

// DoctorConfig holds the optional live-dial probe target.
type DoctorConfig struct {
	TestTarget string `toml:"test_target"`
}

// Config is the whole configuration tree.
type Config struct {
	Server  ServerConfig  `toml:"server"`
	Network NetworkConfig `toml:"network"`
	Auth    AuthConfig    `toml:"auth"`
	Dedup   DedupConfig   `toml:"dedup"`
	Log     LogConfig     `toml:"log"`
	Runtime RuntimeConfig `toml:"runtime"`
	Doctor  DoctorConfig  `toml:"doctor"`
}

// Default returns a Config populated with the documented defaults. Decoding a
// TOML file over it leaves unspecified keys at these values.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Listen:            ":28888",
			ReadHeaderTimeout: Duration(30 * time.Second),
		},
		Network: NetworkConfig{
			BlockPrivate:          true,
			DialTimeout:           Duration(10 * time.Second),
			IdleTimeout:           Duration(60 * time.Second),
			ResponseHeaderTimeout: Duration(30 * time.Second),
		},
		Auth: AuthConfig{Enabled: true},
		Dedup: DedupConfig{
			TTL:           Duration(24 * time.Hour),
			SweepInterval: Duration(5 * time.Minute),
			MaxEntries:    1_000_000,
		},
		Log:     LogConfig{Level: "info", Dir: "log", File: "he-ipv6-proxy.log"},
		Runtime: RuntimeConfig{SelfCheck: true},
	}
}

// Load reads the TOML file at path over the documented defaults, rejects any
// unrecognized TOML keys, and applies the HE_IPV6_PROXY_AUTH_USER and
// HE_IPV6_PROXY_AUTH_PASS environment overrides (only when non-empty).
// Call Validate to verify invariants after loading.
func Load(path string) (*Config, error) {
	cfg := Default()
	meta, err := toml.DecodeFile(path, cfg)
	if err != nil {
		return nil, fmt.Errorf("decode config %s: %w", path, err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("config %s contains unknown key(s): %s", path, strings.Join(keys, ", "))
	}
	if v := os.Getenv("HE_IPV6_PROXY_AUTH_USER"); v != "" {
		cfg.Auth.User = v
	}
	if v := os.Getenv("HE_IPV6_PROXY_AUTH_PASS"); v != "" {
		cfg.Auth.Pass = v
	}
	return cfg, nil
}

// Pool parses the configured IPv6 pool. Validate must have succeeded first.
func (c *Config) Pool() netip.Prefix {
	p, _ := netip.ParsePrefix(c.Network.IPv6Pool)
	return p
}

// AllowPrefixes returns the parsed client allowlist CIDRs. An empty slice means
// any client source address is permitted.
func (c *Config) AllowPrefixes() []netip.Prefix {
	if len(c.Server.AllowCIDRs) == 0 {
		return nil
	}
	out := make([]netip.Prefix, 0, len(c.Server.AllowCIDRs))
	for _, raw := range c.Server.AllowCIDRs {
		if p, err := netip.ParsePrefix(raw); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

// Validate checks the configuration invariants and fills in zero-valued
// durations from the defaults. Errors name the offending value.
func (c *Config) Validate() error {
	defaults := Default()
	if c.Server.Listen == "" {
		c.Server.Listen = defaults.Server.Listen
	}
	if err := validateListenAddr(c.Server.Listen); err != nil {
		return fmt.Errorf("server.listen %q is invalid: %w", c.Server.Listen, err)
	}
	for _, raw := range c.Server.AllowCIDRs {
		p, err := netip.ParsePrefix(raw)
		if err != nil || !p.IsValid() {
			return fmt.Errorf("server.allow_cidrs entry %q is not a valid CIDR prefix", raw)
		}
		if p.Addr().Is4In6() {
			return fmt.Errorf("server.allow_cidrs entry %q must use plain IPv4 notation instead of IPv4-mapped IPv6", raw)
		}
		if p != p.Masked() {
			return fmt.Errorf("server.allow_cidrs entry %q is not masked; use %q", raw, p.Masked())
		}
	}

	if err := fillAndCheckDuration("server.read_header_timeout", &c.Server.ReadHeaderTimeout, defaults.Server.ReadHeaderTimeout, time.Millisecond); err != nil {
		return err
	}
	if err := fillAndCheckDuration("network.dial_timeout", &c.Network.DialTimeout, defaults.Network.DialTimeout, time.Millisecond); err != nil {
		return err
	}
	if err := fillAndCheckDuration("network.idle_timeout", &c.Network.IdleTimeout, defaults.Network.IdleTimeout, time.Millisecond); err != nil {
		return err
	}
	if err := fillAndCheckDuration("network.response_header_timeout", &c.Network.ResponseHeaderTimeout, defaults.Network.ResponseHeaderTimeout, time.Millisecond); err != nil {
		return err
	}
	if err := fillAndCheckDuration("dedup.ttl", &c.Dedup.TTL, defaults.Dedup.TTL, time.Millisecond); err != nil {
		return err
	}
	if err := fillAndCheckDuration("dedup.sweep_interval", &c.Dedup.SweepInterval, defaults.Dedup.SweepInterval, time.Millisecond); err != nil {
		return err
	}
	if c.Dedup.MaxEntries == 0 {
		c.Dedup.MaxEntries = defaults.Dedup.MaxEntries
	}
	if c.Dedup.MaxEntries < 64 {
		return fmt.Errorf("dedup.max_entries (%d) must be at least 64", c.Dedup.MaxEntries)
	}

	p, err := netip.ParsePrefix(c.Network.IPv6Pool)
	if err != nil {
		return fmt.Errorf("network.ipv6_pool %q is not a valid CIDR prefix: %w", c.Network.IPv6Pool, err)
	}
	if !p.IsValid() {
		return fmt.Errorf("network.ipv6_pool %q is not a valid CIDR prefix", c.Network.IPv6Pool)
	}
	if p != p.Masked() {
		return fmt.Errorf("network.ipv6_pool %q is not masked; use %q", c.Network.IPv6Pool, p.Masked())
	}
	if !p.Addr().Is6() || p.Addr().Is4In6() {
		return fmt.Errorf("network.ipv6_pool %q is not an IPv6 prefix", c.Network.IPv6Pool)
	}
	if p.Bits() != 64 {
		return fmt.Errorf("network.ipv6_pool %q must be a /64 prefix, got /%d", c.Network.IPv6Pool, p.Bits())
	}
	if !p.Addr().IsGlobalUnicast() {
		return fmt.Errorf("network.ipv6_pool %q must be a global unicast or ULA IPv6 /64 prefix", c.Network.IPv6Pool)
	}

	if c.Auth.Enabled {
		if c.Auth.User == "" {
			return fmt.Errorf("auth.enabled is true but auth.user is empty (set it in the config or HE_IPV6_PROXY_AUTH_USER)")
		}
		if strings.Contains(c.Auth.User, ":") {
			return fmt.Errorf("auth.user %q must not contain ':' (forbidden by HTTP Basic auth RFC 7617)", c.Auth.User)
		}
		if hasASCIIControl(c.Auth.User) {
			return fmt.Errorf("auth.user must not contain ASCII control characters")
		}
		if c.Auth.Pass == "" {
			return fmt.Errorf("auth.enabled is true but auth.pass is empty (set it in the config or HE_IPV6_PROXY_AUTH_PASS)")
		}
		if hasASCIIControl(c.Auth.Pass) {
			return fmt.Errorf("auth.pass must not contain ASCII control characters")
		}
	}

	switch c.Log.Level {
	case "", "info":
		c.Log.Level = "info"
	case "debug":
	default:
		return fmt.Errorf("log.level %q is not one of info|debug", c.Log.Level)
	}

	// The file name stays inside log.dir: a path separator would silently move
	// the log elsewhere (and out of the unit's writable path).
	if c.Log.File != "" && (strings.ContainsAny(c.Log.File, `/\`) || c.Log.File == "." || c.Log.File == "..") {
		return fmt.Errorf("log.file %q must be a bare file name; the directory goes in log.dir", c.Log.File)
	}

	if c.Doctor.TestTarget != "" {
		ap, err := netip.ParseAddrPort(c.Doctor.TestTarget)
		if err != nil || !ap.Addr().Is6() || ap.Addr().Is4In6() || ap.Port() == 0 {
			return fmt.Errorf("doctor.test_target %q must be a bracketed IPv6 literal with non-zero port (e.g. \"[2001:db8::1]:443\")", c.Doctor.TestTarget)
		}
	}
	return nil
}

func fillAndCheckDuration(field string, dst *Duration, def Duration, min time.Duration) error {
	if *dst == 0 {
		*dst = def
	}
	if dst.Std() < min {
		return fmt.Errorf("%s (%s) must be at least %s", field, dst.Std(), min)
	}
	return nil
}

func validateListenAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if hasASCIIControl(host) || strings.ContainsAny(host, " \t") {
		return fmt.Errorf("invalid host %q", host)
	}
	if _, err := strconv.ParseUint(portStr, 10, 16); err != nil {
		return fmt.Errorf("invalid port %q", portStr)
	}
	return nil
}

func hasASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
