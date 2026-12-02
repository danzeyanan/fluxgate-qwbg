package upstream

import (
	"fmt"
	"strings"

	"github.com/danzeyanan/fluxgate-qwbg/internal/config"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
)

// BuildDeviceProfile constructs a deterministic single-machine fingerprint aligned with Electron conventions.
func BuildDeviceProfile(cfg config.Config) store.DeviceProfile {
	platform := cfg.Platform
	if platform == "" {
		platform = "linux"
	}
	arch := cfg.Arch
	if arch == "" {
		arch = "x64"
	}
	ver := cfg.ClientVersion
	if ver == "" {
		ver = config.DefaultClientVersion
	}
	rel := cfg.ReleaseVersion
	if rel == "" {
		rel = config.DefaultReleaseVersion
	}
	return store.DeviceProfile{
		Platform:       platform,
		Arch:           arch,
		MachineType:    "5",
		MachineOS:      fmt.Sprintf("%s_%s", arch, platform),
		Version:        ver,
		ReleaseVersion: rel,
	}
}

func ClientHeaders(dev store.DeviceProfile) map[string]string {
	ver := dev.Version
	if ver == "" {
		ver = config.DefaultClientVersion
	}
	rel := dev.ReleaseVersion
	if rel == "" {
		rel = config.DefaultReleaseVersion
	}
	parts := strings.Split(rel, "-")
	build := parts[len(parts)-1]
	platform := dev.Platform
	if platform == "" {
		platform = "linux"
	}
	arch := dev.Arch
	if arch == "" {
		arch = "x64"
	}
	return map[string]string{
		"Accept":                     "application/json",
		"User-Agent":                 "QwenWork/" + ver,
		"X-QwenWork-Version":         ver,
		"X-QwenWork-Release-Version": rel,
		"X-QwenWork-Build":           build,
		"X-QwenWork-Platform":        platform,
		"X-QwenWork-Arch":            arch,
		"X-QwenWork-Channel":         "stable",
		"X-QwenWork-App-Mode":        "standard",
	}
}
