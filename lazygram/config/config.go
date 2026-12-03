package config

import (
	"fmt"
	"os"

	"github.com/pelletier/go-toml/v2"
)

type Config struct {
	Name           string         `toml:"name"`
	Source         string         `toml:"source"`
	RunnerGRPC     string         `toml:"runner_grpc"`
	Listen         string         `toml:"listen"`
	Workers        int            `toml:"workers"`
	QueueCapacity  int            `toml:"queue_capacity"`
	QueueSpoolPath string         `toml:"queue_spool_path"`
	API            APIConfig      `toml:"telegram"`
	Security       SecurityConfig `toml:"security"`
	Runtime        RuntimeConfig  `toml:"runtime"`
	Cluster        ClusterConfig  `toml:"cluster"`
}
type APIConfig struct {
	Token          string `toml:"token"`
	WebhookPath    string `toml:"webhook_path"`
	Mode           string `toml:"mode"`
	PollingLimit   int    `toml:"polling_limit"`
	PollingTimeout int    `toml:"polling_timeout_seconds"`
	OffsetPath     string `toml:"polling_offset_path"`
}
type SecurityConfig struct {
	MTLS             bool            `toml:"mtls"`
	Cert             string          `toml:"cert"`
	Key              string          `toml:"key"`
	CA               string          `toml:"ca"`
	WebhookSecret    string          `toml:"webhook_secret"`
	AuditPath        string          `toml:"audit_path"`
	AuditEntries     int             `toml:"audit_entries"`
	Permissions      map[string]bool `toml:"permissions"`
	LuaPolicyPath    string          `toml:"lua_policy_path"`
	TLSAutoReload    bool            `toml:"tls_auto_reload"`
	TLSReloadSeconds int             `toml:"tls_reload_seconds"`
}

type RuntimeConfig struct {
	NativeTimeoutSeconds int    `toml:"native_timeout_seconds"`
	NativeMaxOutputBytes int    `toml:"native_max_output_bytes"`
	NativeMaxProcesses   int    `toml:"native_max_processes"`
	MaxRetries           int    `toml:"max_retries"`
	RetryBaseSeconds     int    `toml:"retry_base_seconds"`
	DeadLetterPath       string `toml:"dead_letter_path"`
	DeadLetterMaxBytes   int64  `toml:"dead_letter_max_bytes"`
	MetricsPath          string `toml:"metrics_path"`
}

type ClusterConfig struct {
	NodeID       string   `toml:"node_id"`
	Members      []string `toml:"members"`
	LeasePath    string   `toml:"lease_path"`
	LeaseSeconds int      `toml:"lease_seconds"`
	QueueDir     string   `toml:"queue_dir"`
}

func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c Config
	if err := toml.Unmarshal(data, &c); err != nil {
		return Config{}, fmt.Errorf("parse TOML: %w", err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}
func (c Config) Validate() error {
	if c.Source == "" {
		return fmt.Errorf("source is required")
	}
	if c.Workers < 0 || c.QueueCapacity < 0 {
		return fmt.Errorf("workers and queue_capacity cannot be negative")
	}
	if !c.Security.MTLS {
		return fmt.Errorf("security.mtls must be true: Rust↔Go access requires mTLS")
	}
	if c.Security.Cert == "" || c.Security.Key == "" || c.Security.CA == "" {
		return fmt.Errorf("mTLS requires cert, key, and ca")
	}
	if c.Security.AuditEntries < 0 {
		return fmt.Errorf("security.audit_entries cannot be negative")
	}
	if c.Runtime.NativeTimeoutSeconds < 0 || c.Runtime.NativeMaxOutputBytes < 0 || c.Runtime.NativeMaxProcesses < 0 || c.Runtime.DeadLetterMaxBytes < 0 {
		return fmt.Errorf("runtime resource limits cannot be negative")
	}
	if c.Security.TLSReloadSeconds < 0 || c.Cluster.LeaseSeconds < 0 {
		return fmt.Errorf("reload and lease intervals cannot be negative")
	}
	if c.Cluster.NodeID == "" && len(c.Cluster.Members) > 0 {
		return fmt.Errorf("cluster.node_id is required when cluster.members is configured")
	}
	if c.API.Mode != "" && c.API.Mode != "webhook" && c.API.Mode != "polling" {
		return fmt.Errorf("telegram.mode must be webhook or polling")
	}
	if c.API.PollingLimit < 0 || c.API.PollingLimit > 100 || c.API.PollingTimeout < 0 || c.API.PollingTimeout > 60 {
		return fmt.Errorf("invalid polling limit or timeout")
	}
	return nil
}
