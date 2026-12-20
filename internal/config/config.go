package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/log"
	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/file"
)

const (
	ClusterNameCustom = "custom"
)

// Config represents the complete configuration
type Config struct {
	// Log
	Log Log `koanf:"log"`
	// Validator is the local validator configuration
	Validator Validator `koanf:"validator"`
	// Cluster is the Solana cluster configuration
	Cluster Cluster `koanf:"cluster"`
	// Prometheus is the Prometheus metrics configuration
	Prometheus Prometheus `koanf:"prometheus"`
	// Failover is the failover decision parameters
	Failover Failover `koanf:"failover"`
	// Update holds update-check settings
	Update Update `koanf:"update"`
	// File is the file that the config was loaded from
	File string `koanf:"-"`
	// GetPublicIPFunc is a function that returns the public IP address of the current validator
	// it defaults to using external services to get the public IP address, useful for testing to set to
	// something else
	GetPublicIPFunc func() (string, error)

	logger *log.Logger
}

// NewConfigParams represents parameters for creating a new Config
type NewConfigParams struct {
	GetPublicIPFunc func() (string, error)
}

// New creates a new Config
func New(params NewConfigParams) (config *Config, err error) {
	config = &Config{
		logger: log.WithPrefix("config"),
	}

	if params.GetPublicIPFunc != nil {
		config.GetPublicIPFunc = params.GetPublicIPFunc
	}

	return config, nil
}

// NewFromConfigFile creates a new Config from a config file path
func NewFromConfigFile(configFile string) (*Config, error) {
	// Create new config
	cfg, err := New(NewConfigParams{})
	if err != nil {
		return nil, err
	}

	// Load from file
	if err := cfg.LoadFromFile(configFile); err != nil {
		return nil, err
	}

	// Initialize
	if err := cfg.Initialize(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// LoadFromFile loads configuration from file into the struct
func (c *Config) LoadFromFile(filePath string) error {
	// Expand ~ to home directory
	if strings.HasPrefix(filePath, "~/") || filePath == "~" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("error getting home directory: %w", err)
		}
		if filePath == "~" {
			filePath = homeDir
		} else {
			filePath = strings.Replace(filePath, "~", homeDir, 1)
		}
	}

	// Resolve to absolute path
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("error resolving absolute path: %w", err)
	}

	// Resolve symlinks to get the actual file path
	resolvedPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		// If EvalSymlinks fails (e.g., path doesn't exist yet), use the absolute path
		// The file provider will handle the actual file opening
		resolvedPath = absPath
	}

	k := koanf.New(".")
	c.File = resolvedPath

	// Set bool defaults that cannot be expressed as Go zero values.
	// k.Set must be called before k.Load so the file can override them.
	k.Set("update.check_enabled", true)       //nolint:errcheck
	k.Set("failover.isolation.enabled", true) //nolint:errcheck
	// 0 disables the network stake check, so its non-zero default must be set the same way.
	k.Set("failover.alpenglow.network_current_stake_ratio_min", defaultNetworkCurrentStakeRatioMin) //nolint:errcheck

	// Load YAML config file
	if err := k.Load(file.Provider(c.File), yaml.Parser()); err != nil {
		return fmt.Errorf("error loading config file: %w", err)
	}

	// Track key presence even for null or empty endpoint declarations.
	c.Cluster.rpcURLsPresent = k.Exists("cluster.rpc_urls")
	c.Cluster.rpcProvidersPresent = k.Exists("cluster.rpc_providers")
	// Priorities must be YAML integers; weak decoding would truncate fractions.
	if providers, ok := k.Get("cluster.rpc_providers").(map[string]interface{}); ok {
		for name, value := range providers {
			if provider, ok := value.(map[string]interface{}); ok {
				if priority, present := provider["priority"]; present {
					switch priority.(type) {
					case int, int64, uint64:
					default:
						return fmt.Errorf("cluster.rpc_providers[%s].priority must be an integer", name)
					}
				}
			}
		}
	}
	// Unmarshal into this config struct
	if err := k.Unmarshal("", c); err != nil {
		return fmt.Errorf("error unmarshaling config: %w", err)
	}

	return nil
}

// Initialize processes and validates the loaded configuration
func (c *Config) Initialize() error {
	// Set defaults
	c.setDefaults()

	// load identity key pair files
	if err := c.Validator.Identities.Load(); err != nil {
		return err
	}

	// validate configuration (after identity files are loaded)
	if err := c.validate(); err != nil {
		return err
	}

	// render failover commands, args and hooks
	err := c.Failover.RenderRoleCommands(RoleCommandTemplateData{
		ActiveIdentityKeypairFile:  c.Validator.Identities.ActiveKeyPairFile,
		ActiveIdentityPubkey:       c.Validator.Identities.ActivePubkey(),
		PassiveIdentityKeypairFile: c.Validator.Identities.PassiveKeyPairFile,
		PassiveIdentityPubkey:      c.Validator.Identities.PassivePubkey(),
		SelfName:                   c.Validator.Name,
	})
	if err != nil {
		return err
	}

	return nil
}

// validate validates the configuration
func (c *Config) validate() error {
	err := c.Log.Validate()
	if err != nil {
		return err
	}

	err = c.Validator.Validate()
	if err != nil {
		return err
	}

	err = c.Cluster.Validate()
	if err != nil {
		return err
	}

	err = c.Prometheus.Validate()
	if err != nil {
		return err
	}

	err = c.Failover.Validate()
	if err != nil {
		return err
	}

	err = c.Failover.Alpenglow.Validate(c.Failover.PollIntervalDuration)
	if err != nil {
		return err
	}

	err = c.Failover.Isolation.Validate(c.Failover.PollIntervalDuration)
	if err != nil {
		return err
	}

	// cluster.rpc_urls may contain the local validator RPC URL, but only when HA peers
	// are configured as mutual --entrypoint flags (enabling direct CRDS gossip exchange).
	// Without mutual --entrypoints, local gossip data for peers may be stale. It is safe
	// as a last-resort fallback alongside other URLs since it is immune to rate limiting.
	validatorRPCHost, err := urlHost(c.Validator.RPCURL)
	if err != nil {
		return fmt.Errorf("failed to parse validator.rpc_url host: %w", err)
	}
	for _, clusterRPCURL := range c.Cluster.ResolvedRPCURLs() {
		clusterRPCHost, err := urlHost(clusterRPCURL)
		if err != nil {
			continue // Already validated in Cluster.Validate()
		}
		if clusterRPCHost == validatorRPCHost {
			label := clusterRPCURL
			if source, ok := c.Cluster.rpcURLLabels[clusterRPCURL]; ok {
				label = source
			}
			setting := "cluster.rpc_urls contains"
			if c.Cluster.RPCProviders != nil {
				setting = "cluster.rpc_providers contains"
			}
			c.logger.Warnf("%s the local validator RPC URL (%s) - ensure HA peers are configured as mutual --entrypoint flags for direct gossip, otherwise peer state may be stale", setting, label)
			break
		}
	}

	// failover.leaderless_confirmation_poll_duration below the 1s floor - clamp and warn
	if c.Failover.LeaderlessConfirmationPollDuration < leaderlessConfirmationPollFloor {
		c.logger.Warnf(
			"failover.leaderless_confirmation_poll_duration %s is below the minimum of %s - clamped to %s; sub-second polling sits inside gossip propagation jitter and increases false-positive failover risk",
			c.Failover.LeaderlessConfirmationPollDuration, leaderlessConfirmationPollFloor, leaderlessConfirmationPollFloor,
		)
		c.Failover.LeaderlessConfirmationPollDuration = leaderlessConfirmationPollFloor
	}

	// failover.dry_run if true print warning
	if c.Failover.DryRun {
		c.logger.Warn("failover.dry_run is true - failovers will dry-run commands only and be no-op")
	}

	// failover.takeover_jitter_duration if below 1s print warning
	if c.Failover.TakeoverJitterDuration > 0 {
		c.logger.Warn("failover.takeover_jitter_duration is deprecated and this value will be ignored - takeover delays are now deterministic based on <zero-indexed gossip state IP rank>*<poll_interval_duration>")
	}

	c.warnAboutDeprecatedSettings()

	// Validate retention and prepare the recording destination when enabled.
	if err := c.Failover.Recording.Prepare(c.File); err != nil {
		return err
	}
	if c.Failover.Recording.Enabled {
		resolvedDir := c.Failover.Recording.ResolvedOutputDir(c.File)
		c.logger.Infof("failover recording enabled - writing to %s", resolvedDir)
	}

	return nil
}

// warnAboutDeprecatedSettings warns about TowerBFT and migration-era settings that are no longer used.
func (c *Config) warnAboutDeprecatedSettings() {
	if c.Cluster.Consensus.Mode != "" || c.Cluster.Consensus.DetectionIntervalDuration != 0 {
		c.logger.Warn("cluster.consensus is deprecated and ignored - solana-validator-ha only supports Alpenglow consensus")
	}
	if c.Failover.DelinquencyBypass {
		c.logger.Warn("failover.delinquency_bypass is deprecated and ignored - Alpenglow vote-lag evidence replaces TowerBFT delinquency")
	}
	if c.Failover.DelinquentSlotDistanceOverride.Enabled || c.Failover.DelinquentSlotDistanceOverride.Value > 0 {
		c.logger.Warn("failover.delinquent_slot_distance_override is deprecated and ignored - use failover.alpenglow.vote_lag_slots_threshold instead")
	}
	if c.Failover.Alpenglow.WarmupSlots > 0 {
		c.logger.Warn("failover.alpenglow.warmup_slots is deprecated and ignored")
	}
}

// setDefaults sets default values for configuration
func (c *Config) setDefaults() {
	c.Log.SetDefaults()
	c.Validator.SetDefaults()
	c.Cluster.SetDefaults()
	c.Prometheus.SetDefaults()
	c.Failover.SetDefaults()
	c.Update.SetDefaults()
}

// urlHost extracts the host:port from a URL
func urlHost(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	return parsed.Host, nil
}
