// Copyright 2026 Red Hat, Inc.
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/coreos/go-systemd/v22/unit"
)

// ProtocolVersion identifies the per-attempt configuration and callback contract
// understood by these assets. It is not a content revision: consumers must pin
// the Go module revision and retain the generated ISO's digest for exact bytes.
const ProtocolVersion = 1

const (
	installService = "install-rhcos-and-restore-seed.service"
	agentPath      = "/usr/local/libexec/ibi-preparation-agent"
	dropinName     = "20-ibi-preparation.conf"
	dropinPath     = "/etc/systemd/system/" + installService + ".d/" + dropinName
)

//go:embed assets/*
var assets embed.FS

// IgnitionOverride returns an Ignition 3.2 fragment for the OpenShift image-based
// installer's ignitionConfigOverride field. It adds generic bootstrap/callback
// support without per-host settings, credentials, or changes to existing SSH keys.
// The installer must provide install-rhcos-and-restore-seed.service; the guest
// verifies its effective Type=oneshot before allowing disk preparation to start.
// Do not also apply AddIgnition to the same configuration.
func IgnitionOverride() ([]byte, error) {
	config, err := newConfig()
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(config, "", "  ")
}

func newConfig() (map[string]any, error) {
	var units, files []any
	for _, name := range []string{"ibi-preparation-bootstrap.service", "ibi-preparation-failed.service"} {
		contents, err := assets.ReadFile("assets/" + name)
		if err != nil {
			return nil, err
		}
		units = append(units, map[string]any{"name": name, "contents": string(contents)})
	}
	for _, file := range []struct {
		name, path string
		mode       int
	}{
		{"ibi-preparation-agent", agentPath, 0755},
		{dropinName, dropinPath, 0644},
	} {
		contents, err := assets.ReadFile("assets/" + file.name)
		if err != nil {
			return nil, err
		}
		files = append(files, map[string]any{
			"path": file.path, "mode": file.mode,
			"contents": map[string]any{"source": "data:;base64," + base64.StdEncoding.EncodeToString(contents)},
		})
	}
	// The installer appends its own systemd units after merging the override.
	// A drop-in file avoids a duplicate installService entry in that unit list.
	return map[string]any{
		"ignition": map[string]any{"version": "3.2.0"},
		"systemd":  map[string]any{"units": units},
		"storage":  map[string]any{"files": files},
	}, nil
}

// AddIgnition extends a complete installer-generated live ISO Ignition. It
// preserves existing SSH keys and preparation commands and validates the
// installation service before adding the same assets as IgnitionOverride.
// Per-host data remains on the configuration ISO. Remote Ignition references
// must be resolved first, and bootstrap assets must not already be present.
func AddIgnition(content []byte) ([]byte, error) {
	var config map[string]any
	if err := json.Unmarshal(content, &config); err != nil {
		return nil, err
	}
	ignition, ok := config["ignition"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("complete Ignition is required")
	}
	version, _ := ignition["version"].(string)
	if !strings.HasPrefix(version, "3.") {
		return nil, fmt.Errorf("Ignition version 3 is required")
	}
	if external, hasExternal := ignition["config"].(map[string]any); hasExternal {
		if merges, hasMerges := external["merge"].([]any); hasMerges && len(merges) != 0 {
			return nil, fmt.Errorf("remote Ignition merges must be resolved before adding preparation units")
		}
		if replace, hasReplace := external["replace"].(map[string]any); hasReplace && replace["source"] != nil {
			return nil, fmt.Errorf("remote Ignition replacement is not supported")
		}
	}

	systemd, ok := config["systemd"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("IBI preparation service is missing")
	}
	units, _ := systemd["units"].([]any)
	found := 0
	for _, value := range units {
		service, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid Ignition unit")
		}
		name, _ := service["name"].(string)
		if name == "ibi-preparation-bootstrap.service" || name == "ibi-preparation-failed.service" {
			return nil, fmt.Errorf("preparation units already exist")
		}
		if name != installService {
			continue
		}
		found++
		if service["mask"] == true {
			return nil, fmt.Errorf("disk preparation service must not be masked")
		}
		if err := requireOneshot(service); err != nil {
			return nil, err
		}
	}
	if found != 1 {
		return nil, fmt.Errorf("exactly one IBI disk preparation service is required")
	}
	storage, _ := config["storage"].(map[string]any)
	if storage == nil {
		storage = map[string]any{}
		config["storage"] = storage
	}
	files, _ := storage["files"].([]any)
	for _, value := range files {
		if file, ok := value.(map[string]any); ok && (file["path"] == agentPath || file["path"] == dropinPath) {
			return nil, fmt.Errorf("preparation asset path already exists: %v", file["path"])
		}
	}
	additions, err := newConfig()
	if err != nil {
		return nil, err
	}
	systemd["units"] = append(units, additions["systemd"].(map[string]any)["units"].([]any)...)
	storage["files"] = append(files, additions["storage"].(map[string]any)["files"].([]any)...)
	return json.MarshalIndent(config, "", "  ")
}

// ExecStartPost reports completion only for a foreground oneshot command.
// A simple/exec service would report success while preparation was running.
func requireOneshot(service map[string]any) error {
	contents, _ := service["contents"].(string)
	parts := map[string]string{"": contents}
	dropins, _ := service["dropins"].([]any)
	for _, value := range dropins {
		dropin, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid disk preparation drop-in")
		}
		name, _ := dropin["name"].(string)
		if _, duplicate := parts[name]; duplicate || name == dropinName {
			return fmt.Errorf("duplicate disk preparation drop-in")
		}
		parts[name], _ = dropin["contents"].(string)
	}

	names := make([]string, 0, len(parts))
	for name := range parts {
		names = append(names, name)
	}
	sort.Strings(names)
	serviceType := ""
	for _, name := range names {
		options, err := unit.DeserializeOptions(strings.NewReader(parts[name]))
		if err != nil {
			return fmt.Errorf("invalid disk preparation service: %w", err)
		}
		for _, option := range options {
			if option.Section == "Service" && option.Name == "Type" {
				serviceType = option.Value
			}
		}
	}
	if serviceType != "oneshot" {
		return fmt.Errorf("disk preparation service must use Type=oneshot to report terminal completion")
	}
	return nil
}
