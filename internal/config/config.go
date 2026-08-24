// Package config defines Repolica's provider-neutral configuration model and
// validates configuration files before they reach the replication engine.
package config

import (
	"bytes"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	ProviderGitHub = "github"
	ProviderGitLab = "gitlab"

	VisibilityPublic  Visibility = "public"
	VisibilityPrivate Visibility = "private"

	defaultSyncInterval = 10 * time.Minute
	defaultConcurrency  = 1
	defaultCacheDir     = "data/mirrors"
)

var environmentVariableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Config describes replication intent. It deliberately contains token
// environment-variable names, never resolved token values.
type Config struct {
	Source       SourceConfig     `yaml:"source"`
	Targets      []TargetConfig   `yaml:"targets"`
	Repositories RepositoryFilter `yaml:"repositories"`
	Sync         SyncConfig       `yaml:"sync"`
	Backup       BackupConfig     `yaml:"backup"`
}

// SourceConfig identifies the authoritative repository provider. Exactly one
// of Owner or Organization must be configured for GitHub discovery.
type SourceConfig struct {
	Provider     string `yaml:"provider"`
	Owner        string `yaml:"owner"`
	Organization string `yaml:"organization"`
	TokenEnv     string `yaml:"token_env"`
}

// TargetConfig identifies a destination provider and namespace.
type TargetConfig struct {
	Name      string `yaml:"name"`
	Provider  string `yaml:"provider"`
	URL       string `yaml:"url"`
	Namespace string `yaml:"namespace"`
	TokenEnv  string `yaml:"token_env"`
}

// RepositoryFilter controls which discovered repositories are considered.
// An empty visibility list means all supported visibilities.
type RepositoryFilter struct {
	Visibility []Visibility `yaml:"visibility"`
	Include    []string     `yaml:"include"`
	Exclude    []string     `yaml:"exclude"`
}

// SyncConfig controls one-shot and daemon synchronization runs, including
// verification and the persistent local mirror cache.
type SyncConfig struct {
	Interval    string `yaml:"interval"`
	Concurrency int    `yaml:"concurrency"`
	Prune       bool   `yaml:"prune"`
	Verify      bool   `yaml:"verify"`
	CacheDir    string `yaml:"cache_dir"`
}

// BackupConfig reserves the independent snapshot settings for a later
// implementation stage.
type BackupConfig struct {
	Enabled bool `yaml:"enabled"`
}

// Visibility is the provider-neutral visibility classification used by the
// source and target adapters.
type Visibility string

// ValidationErrors contains all configuration errors found in one pass.
type ValidationErrors []error

func (e ValidationErrors) Error() string {
	if len(e) == 0 {
		return ""
	}

	var builder strings.Builder
	if len(e) == 1 {
		return e[0].Error()
	}
	builder.WriteString("configuration validation failed:")
	for _, err := range e {
		fmt.Fprintf(&builder, "\n- %s", err)
	}
	return builder.String()
}

// Unwrap lets callers use errors.Is/errors.As with individual validation
// errors while preserving the actionable aggregate message.
func (e ValidationErrors) Unwrap() []error { return []error(e) }

// Load reads, parses, normalizes, and validates a YAML configuration file.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %q: %w", path, err)
	}
	return Parse(data)
}

// Parse parses, normalizes, and validates YAML configuration data.
func Parse(data []byte) (Config, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return Config{}, fmt.Errorf("parse config: file is empty")
	}

	var cfg Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}

	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Config{}, fmt.Errorf("parse config: multiple YAML documents are not supported")
		}
		return Config{}, fmt.Errorf("parse config: %w", err)
	}

	cfg.normalize()
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks the configuration without reading any token values.
func (c Config) Validate() error {
	errors := make([]error, 0)

	if err := validateProvider("source.provider", c.Source.Provider, ProviderGitHub); err != nil {
		errors = append(errors, err)
	}
	owner := strings.TrimSpace(c.Source.Owner)
	organization := strings.TrimSpace(c.Source.Organization)
	if owner == "" && organization == "" {
		errors = append(errors, fmt.Errorf("source.owner is required unless source.organization is configured"))
	}
	if owner != "" && organization != "" {
		errors = append(errors, fmt.Errorf("source.owner and source.organization cannot both be configured"))
	}
	if err := validateTokenEnv("source.token_env", c.Source.TokenEnv); err != nil {
		errors = append(errors, err)
	}

	if len(c.Targets) == 0 {
		errors = append(errors, fmt.Errorf("targets must contain at least one target"))
	}
	targetNames := make(map[string]struct{}, len(c.Targets))
	for index, target := range c.Targets {
		path := fmt.Sprintf("targets[%d]", index)
		if strings.TrimSpace(target.Name) == "" {
			errors = append(errors, fmt.Errorf("%s.name is required", path))
		} else if _, exists := targetNames[target.Name]; exists {
			errors = append(errors, fmt.Errorf("%s.name %q is duplicated", path, target.Name))
		} else {
			targetNames[target.Name] = struct{}{}
		}
		if err := validateProvider(path+".provider", target.Provider, ProviderGitLab); err != nil {
			errors = append(errors, err)
		}
		if err := validateGitLabURL(path+".url", target.URL); err != nil {
			errors = append(errors, err)
		}
		if strings.TrimSpace(target.Namespace) == "" {
			errors = append(errors, fmt.Errorf("%s.namespace is required", path))
		} else if strings.ContainsAny(target.Namespace, "\t\r\n ") {
			errors = append(errors, fmt.Errorf("%s.namespace must not contain whitespace", path))
		}
		if err := validateTokenEnv(path+".token_env", target.TokenEnv); err != nil {
			errors = append(errors, err)
		}
	}

	for index, visibility := range c.Repositories.Visibility {
		path := fmt.Sprintf("repositories.visibility[%d]", index)
		switch visibility {
		case VisibilityPublic, VisibilityPrivate:
		default:
			errors = append(errors, fmt.Errorf("%s must be one of %q or %q, got %q", path, VisibilityPublic, VisibilityPrivate, visibility))
		}
	}
	errors = append(errors, validateRepositoryNames("repositories.include", c.Repositories.Include)...)
	errors = append(errors, validateRepositoryNames("repositories.exclude", c.Repositories.Exclude)...)
	if overlap := repositoryOverlap(c.Repositories.Include, c.Repositories.Exclude); overlap != "" {
		errors = append(errors, fmt.Errorf("repository %q appears in both repositories.include and repositories.exclude", overlap))
	}

	interval, err := time.ParseDuration(strings.TrimSpace(c.Sync.Interval))
	if err != nil {
		errors = append(errors, fmt.Errorf("sync.interval must be a valid positive duration such as 10m: %w", err))
	} else if interval <= 0 {
		errors = append(errors, fmt.Errorf("sync.interval must be greater than zero, got %q", c.Sync.Interval))
	}
	if c.Sync.Concurrency < 1 {
		errors = append(errors, fmt.Errorf("sync.concurrency must be at least 1, got %d", c.Sync.Concurrency))
	}

	if len(errors) > 0 {
		return ValidationErrors(errors)
	}
	return nil
}

// Interval returns the validated synchronization interval as a time.Duration.
func (c Config) Interval() time.Duration {
	interval, _ := time.ParseDuration(c.Sync.Interval)
	return interval
}

// SourceToken resolves the source token at execution time. The token is not
// stored in Config and is never included in errors from this method.
func (c Config) SourceToken() (string, error) {
	return c.Source.Token()
}

// Token resolves the source token at execution time. The token is not stored
// in SourceConfig and is never included in errors from this method.
func (s SourceConfig) Token() (string, error) {
	return resolveToken(s.TokenEnv)
}

// Token resolves a target token at execution time. The token is not stored in
// TargetConfig and is never included in errors from this method.
func (t TargetConfig) Token() (string, error) {
	return resolveToken(t.TokenEnv)
}

func (c *Config) normalize() {
	c.Source.Provider = normalizeProvider(c.Source.Provider)
	c.Source.Owner = strings.TrimSpace(c.Source.Owner)
	c.Source.Organization = strings.TrimSpace(c.Source.Organization)
	c.Source.TokenEnv = strings.TrimSpace(c.Source.TokenEnv)
	for index := range c.Targets {
		c.Targets[index].Name = strings.TrimSpace(c.Targets[index].Name)
		c.Targets[index].Provider = normalizeProvider(c.Targets[index].Provider)
		c.Targets[index].URL = strings.TrimSpace(c.Targets[index].URL)
		c.Targets[index].Namespace = strings.TrimSpace(c.Targets[index].Namespace)
		c.Targets[index].TokenEnv = strings.TrimSpace(c.Targets[index].TokenEnv)
	}
	for index := range c.Repositories.Visibility {
		c.Repositories.Visibility[index] = Visibility(strings.ToLower(strings.TrimSpace(string(c.Repositories.Visibility[index]))))
	}
	for index := range c.Repositories.Include {
		c.Repositories.Include[index] = strings.TrimSpace(c.Repositories.Include[index])
	}
	for index := range c.Repositories.Exclude {
		c.Repositories.Exclude[index] = strings.TrimSpace(c.Repositories.Exclude[index])
	}
	c.Sync.Interval = strings.TrimSpace(c.Sync.Interval)
	c.Sync.CacheDir = strings.TrimSpace(c.Sync.CacheDir)
}

func (c *Config) applyDefaults() {
	if c.Sync.Interval == "" {
		c.Sync.Interval = defaultSyncInterval.String()
	}
	if c.Sync.Concurrency == 0 {
		c.Sync.Concurrency = defaultConcurrency
	}
	if c.Sync.CacheDir == "" {
		c.Sync.CacheDir = defaultCacheDir
	}
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

func validateProvider(path, provider, expected string) error {
	if provider == "" {
		return fmt.Errorf("%s is required", path)
	}
	if provider != expected {
		return fmt.Errorf("%s must be %q for v0.1, got %q", path, expected, provider)
	}
	return nil
}

func validateTokenEnv(path, name string) error {
	if name == "" {
		return fmt.Errorf("%s is required and must name an environment variable", path)
	}
	if !environmentVariableName.MatchString(name) {
		return fmt.Errorf("%s must be a valid environment variable name, got %q", path, name)
	}
	return nil
}

func validateGitLabURL(path, rawURL string) error {
	if rawURL == "" {
		return fmt.Errorf("%s is required", path)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("%s must be a valid HTTP(S) URL: %w", path, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%s must use http or https, got %q", path, parsed.Scheme)
	}
	if parsed.Host == "" {
		return fmt.Errorf("%s must include a host", path)
	}
	if parsed.User != nil {
		return fmt.Errorf("%s must not contain username or password information", path)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("%s must not contain a query or fragment", path)
	}
	return nil
}

func validateRepositoryNames(path string, names []string) []error {
	seen := make(map[string]struct{}, len(names))
	errors := make([]error, 0)
	for index, name := range names {
		if name == "" {
			errors = append(errors, fmt.Errorf("%s[%d] must not be empty", path, index))
			continue
		}
		if _, exists := seen[name]; exists {
			errors = append(errors, fmt.Errorf("%s[%d] duplicates repository %q", path, index, name))
			continue
		}
		seen[name] = struct{}{}
	}
	return errors
}

func repositoryOverlap(include, exclude []string) string {
	excluded := make(map[string]struct{}, len(exclude))
	for _, name := range exclude {
		excluded[name] = struct{}{}
	}
	for _, name := range include {
		if _, exists := excluded[name]; exists {
			return name
		}
	}
	return ""
}

func resolveToken(environmentName string) (string, error) {
	if err := validateTokenEnv("token_env", environmentName); err != nil {
		return "", err
	}
	value, ok := os.LookupEnv(environmentName)
	if !ok || value == "" {
		return "", fmt.Errorf("token environment variable %q is not set", environmentName)
	}
	return value, nil
}
