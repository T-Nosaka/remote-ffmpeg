package main

import (
	"encoding/json"
	"fmt"
	"os"
)

// Config holds everything the orchestrator needs. Secrets are never stored here:
// OCI auth comes from the OCI config file / instance metadata, SSH auth from a key file.
type Config struct {
	Region              string  `json:"region"`
	CompartmentID       string  `json:"compartment_id"`
	SubnetID            string  `json:"subnet_id"`
	AvailabilityDomain  string  `json:"availability_domain"`
	ImageID             string  `json:"image_id"` // golden image: Ubuntu + SSH + Docker
	Shape               string  `json:"shape"`
	Ocpus               float32 `json:"ocpus"`
	MemoryGB            float32 `json:"memory_gb"`
	BootVolumeGB        int64   `json:"boot_volume_gb"`     // floor; grown for large inputs
	BootVolumeMaxGB     int64   `json:"boot_volume_max_gb"` // hard cap; default 500
	LogFile             string  `json:"log_file"`           // append logf output here too; default /app/logs/remote-enc.log
	Bucket              string  `json:"bucket"`
	Namespace           string  `json:"namespace"`
	WorkerImage         string  `json:"worker_image"` // OCIR ref of the ffmpeg worker container
	SSHUser             string  `json:"ssh_user"`
	SSHKeyPath          string  `json:"ssh_key_path"`
	SSHPublicKeyPath    string  `json:"ssh_public_key_path"` // optional; defaults to SSHKeyPath + ".pub"
	SSHPort             int     `json:"ssh_port"`
	LocalFFmpeg         string  `json:"local_ffmpeg"`
	OCIConfigPath       string  `json:"oci_config_path"` // optional; empty = default provider chain
	OCIProfile          string  `json:"oci_profile"`
	FallbackOnFailure   *bool   `json:"fallback_on_failure"` // default true
	Preemptible         *bool   `json:"preemptible"`         // default true; some shapes (e.g. A4.Flex) do not support preemptible
	KeepInstanceOnError bool    `json:"keep_instance_on_error"`

	LaunchTimeoutSec int `json:"launch_timeout_sec"` // default 300
	SSHTimeoutSec    int `json:"ssh_timeout_sec"`    // default 300
	EncodeMaxSec     int `json:"encode_max_sec"`     // 0 = duration*4 + 1800
}

func (c *Config) preemptible() bool {
	if c.Preemptible == nil {
		return true
	}
	return *c.Preemptible
}

func (c *Config) fallback() bool {
	if c.FallbackOnFailure == nil {
		return true
	}
	return *c.FallbackOnFailure
}

func (c *Config) applyDefaults() {
	if c.Shape == "" {
		c.Shape = "VM.Standard.E6.Flex"
	}
	if c.Ocpus == 0 {
		c.Ocpus = 16
	}
	if c.MemoryGB == 0 {
		c.MemoryGB = 16
	}
	if c.BootVolumeGB == 0 {
		c.BootVolumeGB = 50
	}
	if c.BootVolumeMaxGB == 0 {
		c.BootVolumeMaxGB = 500
	}
	if c.LogFile == "" {
		if v := os.Getenv("REMOTE_ENC_LOG"); v != "" {
			c.LogFile = v
		} else {
			c.LogFile = "/app/logs/remote-enc.log"
		}
	}
	if c.SSHUser == "" {
		c.SSHUser = "ubuntu"
	}
	if c.SSHPort == 0 {
		c.SSHPort = 22
	}
	if c.LocalFFmpeg == "" {
		if v := os.Getenv("FFMPEG"); v != "" {
			c.LocalFFmpeg = v
		} else {
			c.LocalFFmpeg = "ffmpeg"
		}
	}
	if c.OCIProfile == "" {
		c.OCIProfile = "DEFAULT"
	}
	if c.LaunchTimeoutSec == 0 {
		c.LaunchTimeoutSec = 300
	}
	if c.SSHTimeoutSec == 0 {
		c.SSHTimeoutSec = 300
	}
	if c.SSHPublicKeyPath == "" && c.SSHKeyPath != "" {
		c.SSHPublicKeyPath = c.SSHKeyPath + ".pub"
	}
}

// validateRemote checks fields required for the remote path (not needed for --local-only).
func (c *Config) validateRemote() error {
	required := map[string]string{
		"compartment_id":      c.CompartmentID,
		"subnet_id":           c.SubnetID,
		"availability_domain": c.AvailabilityDomain,
		"image_id":            c.ImageID,
		"bucket":              c.Bucket,
		"namespace":           c.Namespace,
		"worker_image":        c.WorkerImage,
		"ssh_key_path":        c.SSHKeyPath,
	}
	for k, v := range required {
		if v == "" {
			return fmt.Errorf("config: %s is required", k)
		}
	}
	if _, err := os.Stat(c.SSHKeyPath); err != nil {
		return fmt.Errorf("config: ssh_key_path: %w", err)
	}
	if _, err := os.Stat(c.SSHPublicKeyPath); err != nil {
		return fmt.Errorf("config: ssh_public_key_path: %w", err)
	}
	return nil
}

func loadConfig(path string) (*Config, error) {
	cfg := &Config{}
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		if err := json.Unmarshal(b, cfg); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	}
	cfg.applyDefaults()
	return cfg, nil
}

// Job is written by enc265remote.js: the ffmpeg argv (with {INPUT}/{OUTPUT}
// placeholders) exactly as the local enc265l.js would have built it.
type Job struct {
	DurationSec float64  `json:"duration_sec"`
	FFmpegArgs  []string `json:"ffmpeg_args"`
}

func loadJob(path string) (*Job, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read job: %w", err)
	}
	var j Job
	if err := json.Unmarshal(b, &j); err != nil {
		return nil, fmt.Errorf("parse job: %w", err)
	}
	if len(j.FFmpegArgs) == 0 {
		return nil, fmt.Errorf("job: ffmpeg_args is empty")
	}
	return &j, nil
}

// bootVolumeGB picks the worker boot volume size. The configured
// boot_volume_gb is a floor; for large inputs the volume grows to
// input*1.3 + 10GiB (input TS plus encoded output plus OS/docker headroom),
// rounded up to whole GiB. Needing more than the cap is an error so a
// runaway size never launches (billing guard); the caller falls back locally.
func bootVolumeGB(inputSize, floorGB, maxGB int64) (int64, error) {
	const gib = 1024 * 1024 * 1024
	need := (inputSize*13/10 + 10*gib + gib - 1) / gib
	if need <= floorGB {
		return floorGB, nil
	}
	if need > maxGB {
		return 0, fmt.Errorf("boot volume: input %d bytes needs %dGB, over cap %dGB", inputSize, need, maxGB)
	}
	return need, nil
}
