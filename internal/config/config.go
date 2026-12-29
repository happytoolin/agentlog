// Package config loads and saves agentlog's TOML configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/happytoolin/agentlog/internal/redact"
	"github.com/happytoolin/agentlog/internal/slim"
)

// Config is the whole configuration file.
type Config struct {
	// Machine is the fixed name of this machine in the store. It must not change later.
	Machine string `toml:"machine"`
	// Store is the local Parquet store. Every machine's data is mirrored here.
	Store string `toml:"store"`
	// Sources are the live sources read on every sync (see `agentlog sources`).
	Sources []string `toml:"sources"`
	// Interval is how often the scheduled job runs, for example "1h" or "30m".
	Interval string `toml:"interval"`
	// RootDirs hold extra home-like folders, one per subfolder, such as traces copied
	// out of cloud sandboxes. Subfolder <name> is stored as machine "<machine>.<name>".
	RootDirs []string `toml:"root_dirs"`

	S3     S3     `toml:"s3"`
	Local  Local  `toml:"local"`
	Search Search `toml:"search"`
	Redact Redact `toml:"redact"`
	Slim   Slim   `toml:"slim,omitempty"`
	Prices Prices `toml:"prices,omitempty"`

	Charts []Chart `toml:"charts,omitempty"`

	path string
}

// Prices configures what model calls are priced with.
type Prices struct {
	// Update is on unless set to false: sync downloads the public price lists of LiteLLM and
	// models.dev once a day. The request says nothing about you or your sessions.
	Update *bool `toml:"update,omitempty"`
}

// Search configures the local full-text index (SQLite, in the state folder, never synced).
type Search struct {
	// Index is on unless set to false. The index takes about a third of the store's size.
	Index *bool `toml:"index,omitempty"`
}

// Redact configures what is replaced with [REDACTED:<kind>] before rows are stored or
// uploaded. See the package redact.
type Redact struct {
	// Off stores text exactly as the agents wrote it.
	Off bool `toml:"off,omitempty"`
	// Presets are built-in sets of rules: "secrets" (used when this is not set), "gitleaks"
	// and "pii". An empty list leaves only Rules and Patterns.
	Presets []string `toml:"presets,omitempty"`
	// Rules are files in the gitleaks format.
	Rules []string `toml:"rules,omitempty"`
	// Patterns are extra RE2 regular expressions to redact.
	Patterns []string `toml:"patterns,omitempty"`
	// Skip names rules to leave out, for example "email".
	Skip []string `toml:"skip,omitempty"`
	// Allow are RE2 patterns: a match that contains one is kept.
	Allow []string `toml:"allow,omitempty"`
	// Filters are programs that redact new text after the rules. See redact.Filter.
	Filters []Filter `toml:"filters,omitempty"`
}

// Slim says what to give up so that the store takes less space. See the package slim. It applies
// to new lines, and once to what this machine has stored already.
type Slim struct {
	// DropEncrypted leaves out encrypted reasoning and signatures, which only the provider can read.
	DropEncrypted bool `toml:"drop_encrypted,omitempty"`
	// DropRequestLogs leaves out the contents of Claude Code's logs of its API requests.
	DropRequestLogs bool `toml:"drop_request_logs,omitempty"`
	// WebpImages stores PNG and JPEG images as WebP, which loses a little sharpness.
	WebpImages bool `toml:"webp_images,omitempty"`
}

// Options are the settings in the form that slim.Configure takes.
func (s Slim) Options() slim.Options {
	return slim.Options{Encrypted: s.DropEncrypted, RequestLogs: s.DropRequestLogs, Images: s.WebpImages}
}

// Filter is a program that redacts text.
type Filter struct {
	Name    string `toml:"name"`
	Command string `toml:"command"`
}

// Options are the settings in the form that redact.Configure takes.
func (r Redact) Options() redact.Options {
	o := redact.Options{Off: r.Off, Presets: r.Presets, Patterns: r.Patterns, Skip: r.Skip, Allow: r.Allow}
	for _, f := range r.Rules {
		o.Files = append(o.Files, Expand(f))
	}
	return o
}

// Chart is a chart of the user's own on the Insights page: a SELECT over the views t and
// t_raw, whose first column is the label and whose second is the number.
type Chart struct {
	Title string `toml:"title"`
	SQL   string `toml:"sql"`
}

// SearchIndexDisabled reports whether sync should skip the search index.
func (c *Config) SearchIndexDisabled() bool { return c.Search.Index != nil && !*c.Search.Index }

// PriceUpdateDisabled reports whether sync should not download prices.
func (c *Config) PriceUpdateDisabled() bool { return c.Prices.Update != nil && !*c.Prices.Update }

// S3 is an S3-compatible bucket (AWS S3, Cloudflare R2, MinIO, Backblaze B2, ...).
type S3 struct {
	Enabled  bool   `toml:"enabled"`
	Endpoint string `toml:"endpoint"` // empty for AWS S3
	Region   string `toml:"region"`   // "auto" for R2
	Bucket   string `toml:"bucket"`
	Prefix   string `toml:"prefix"`
	// Pull mirrors the other machines' data into the local store.
	Pull bool `toml:"pull"`
	// Keychain: the keys are in the system's keychain (agentlog keys set).
	Keychain bool `toml:"keychain,omitempty"`
	// KeyCommand prints the keys, for example from a password manager.
	KeyCommand string `toml:"key_command,omitempty"`
	// Keys in the config itself. See S3Keys for the other places.
	AccessKeyID     string `toml:"access_key_id"`
	SecretAccessKey string `toml:"secret_access_key"`
	// EnvFile is a KEY=VALUE file with the keys (AGENTLOG_S3_*, AWS_*, or R2_*).
	EnvFile   string `toml:"env_file"`
	AllowHTTP bool   `toml:"allow_http,omitempty"`
	PathStyle bool   `toml:"path_style"`
}

// Local copies the store to other folders, such as an external drive or a NAS.
type Local struct {
	CopyTo []string `toml:"copy_to"`
}

var machineRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Dir is agentlog's config folder: $AGENTLOG_HOME or ~/.config/agentlog on every OS.
func Dir() string {
	if d := os.Getenv("AGENTLOG_HOME"); d != "" {
		return d
	}
	return filepath.Join(Home(), ".config", "agentlog")
}

// StateDir holds the ingest state and logs.
func StateDir() string {
	if d := os.Getenv("AGENTLOG_STATE"); d != "" {
		return d
	}
	return filepath.Join(Home(), ".local", "state", "agentlog")
}

// Path is the config file path.
func Path() string {
	if p := os.Getenv("AGENTLOG_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(Dir(), "config.toml")
}

func Home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		panic(err)
	}
	return h
}

// Expand replaces a leading ~ with the home folder.
func Expand(p string) string {
	if p == "~" {
		return Home()
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(Home(), p[2:])
	}
	return p
}

// Default is the configuration that `agentlog init` starts from.
func Default() *Config {
	return &Config{
		Store:    "~/.agentlog/store",
		Sources:  []string{"claude", "codex", "cursor", "pi"},
		Interval: "1h",
		S3:       S3{Region: "auto", Pull: true},
		path:     Path(),
	}
}

// ErrNotConfigured means there is no config file yet.
var ErrNotConfigured = errors.New("agentlog is not set up: run `agentlog init`")

// Load reads the config file.
func Load() (*Config, error) {
	p := Path()
	c := Default()
	c.Sources = nil
	if _, err := toml.DecodeFile(p, c); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotConfigured
		}
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	c.path = p
	if err := c.Validate(); err != nil {
		return c, err
	}
	slim.Configure(c.Slim.Options())
	if err := redact.Configure(c.Redact.Options()); err != nil {
		return c, err
	}
	var fs []redact.Filter
	for _, f := range c.Redact.Filters {
		fs = append(fs, redact.Filter{Name: f.Name, Command: f.Command})
	}
	return c, redact.SetFilters(fs)
}

// Validate checks the values that would corrupt the store if wrong.
func (c *Config) Validate() error {
	if !machineRE.MatchString(c.Machine) {
		return fmt.Errorf("machine %q: use lowercase letters, digits and dashes", c.Machine)
	}
	if c.Store == "" {
		return errors.New("store is empty")
	}
	if _, err := c.IntervalDuration(); err != nil {
		return err
	}
	if c.S3.Enabled && c.S3.Bucket == "" {
		return errors.New("s3.bucket is empty")
	}
	return nil
}

func (c *Config) IntervalDuration() (time.Duration, error) {
	d, err := time.ParseDuration(c.Interval)
	if err != nil || d < time.Minute {
		return 0, fmt.Errorf("interval %q: use a duration of at least 1m, such as 30m or 1h", c.Interval)
	}
	return d, nil
}

func (c *Config) StoreDir() string { return Expand(c.Store) }

// Save writes the config file with owner-only permissions, because it can hold keys.
func (c *Config) Save() error {
	if err := c.Validate(); err != nil {
		return err
	}
	p := c.path
	if p == "" {
		p = Path()
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".config-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	fmt.Fprintln(f, "# agentlog configuration. Docs: https://github.com/happytoolin/agentlog")
	if err := toml.NewEncoder(f).Encode(c); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
