// Copyright 2026 Red Hat, Inc.
// SPDX-License-Identifier: Apache-2.0

package bootstrap_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/coreos/ignition/v2/config/merge"
	ignition "github.com/coreos/ignition/v2/config/v3_2/types"
	"github.com/coreos/ignition/v2/config/validate"
	"github.com/openshift/image-based-install-operator/pkg/preparation/bootstrap"
)

const (
	installService = "install-rhcos-and-restore-seed.service"
	agentPath      = "/usr/local/libexec/ibi-preparation-agent"
	dropinPath     = "/etc/systemd/system/" + installService + ".d/20-ibi-preparation.conf"
	completeConfig = `{"ignition":{"version":"3.2.0"},"passwd":{"users":[{"name":"core","sshAuthorizedKeys":["existing-key"]}]},"storage":{"files":[{"path":"/var/tmp/original","mode":384,"contents":{"source":"data:,keep"}}]},"systemd":{"units":[{"name":"install-rhcos-and-restore-seed.service","contents":"[Service]\nType=oneshot\nExecStart=/prepare"}]}}`
)

func decodeConfig(t *testing.T, raw []byte) ignition.Config {
	t.Helper()
	var config ignition.Config
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	if report := validate.ValidateWithContext(config, raw); report.IsFatal() {
		t.Fatalf("invalid Ignition: %s", report.String())
	}
	return config
}

func fileContents(t *testing.T, config ignition.Config, path string, mode int) []byte {
	t.Helper()
	for _, file := range config.Storage.Files {
		if file.Path != path {
			continue
		}
		if file.Mode == nil || *file.Mode != mode || file.Contents.Source == nil {
			t.Fatalf("incorrect mode or missing contents: %+v", file)
		}
		encoded, found := strings.CutPrefix(*file.Contents.Source, "data:;base64,")
		if !found {
			t.Fatalf("asset %s is not embedded in Ignition", path)
		}
		contents, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		return contents
	}
	t.Fatalf("missing asset %s", path)
	return nil
}

func checkAssets(t *testing.T, config ignition.Config) {
	t.Helper()
	dropin := string(fileContents(t, config, dropinPath, 0644))
	for _, expected := range []string{
		"Requires=ibi-preparation-bootstrap.service",
		"After=ibi-preparation-bootstrap.service",
		"OnFailure=ibi-preparation-failed.service",
		"ExecStartPost=/usr/local/libexec/ibi-preparation-agent report success",
	} {
		if !strings.Contains(dropin, expected) {
			t.Fatalf("drop-in missing %q", expected)
		}
	}
	if !bytes.HasPrefix(fileContents(t, config, agentPath, 0755), []byte("#!/bin/bash\n")) {
		t.Fatal("preparation agent is not executable Bash")
	}
	units := map[string]string{}
	for _, service := range config.Systemd.Units {
		if service.Contents != nil {
			units[service.Name] = *service.Contents
		}
	}
	for name, command := range map[string]string{
		"ibi-preparation-bootstrap.service": "ExecStart=/usr/local/libexec/ibi-preparation-agent bootstrap",
		"ibi-preparation-failed.service":    "ExecStart=/usr/local/libexec/ibi-preparation-agent report failure",
	} {
		if !strings.Contains(units[name], command) || !strings.Contains(units[name], "Type=oneshot") {
			t.Fatalf("incorrect unit %s: %s", name, units[name])
		}
	}
}

func TestIgnitionOverrideComposesBeforeInstallerUnits(t *testing.T) {
	raw, err := bootstrap.IgnitionOverride()
	if err != nil {
		t.Fatal(err)
	}
	override := decodeConfig(t, raw)
	checkAssets(t, override)
	if override.Ignition.Version != "3.2.0" || len(override.Passwd.Users) != 0 {
		t.Fatal("override changed installer version or SSH configuration")
	}
	for _, service := range override.Systemd.Units {
		if service.Name == installService {
			t.Fatal("override duplicates the installer's subsequently appended unit")
		}
	}

	// Match the installer's ordering: merge the override, then append its units.
	// Use the real Ignition merge implementation, without pulling the installer
	// binary's cloud-provider dependencies into this public package's tests.
	base := decodeConfig(t, []byte(completeConfig))
	installerUnits := base.Systemd.Units
	base.Systemd.Units = nil
	value, _ := merge.MergeStructTranscribe(base, override)
	merged := value.(ignition.Config)
	merged.Systemd.Units = append(merged.Systemd.Units, installerUnits...)
	data, err := json.Marshal(merged)
	if err != nil {
		t.Fatal(err)
	}
	result := decodeConfig(t, data)
	checkAssets(t, result)
	if len(result.Systemd.Units) != 3 || len(result.Storage.Files) != 3 ||
		string(result.Passwd.Users[0].SSHAuthorizedKeys[0]) != "existing-key" ||
		*result.Systemd.Units[2].Contents != "[Service]\nType=oneshot\nExecStart=/prepare" ||
		result.Storage.Files[0].Path != "/var/tmp/original" {
		t.Fatal("installer composition lost SSH keys, files, or preparation commands")
	}
}

func TestAddIgnitionPreservesInstallerConfiguration(t *testing.T) {
	raw, err := bootstrap.AddIgnition([]byte(completeConfig))
	if err != nil {
		t.Fatal(err)
	}
	config := decodeConfig(t, raw)
	checkAssets(t, config)
	if len(config.Systemd.Units) != 3 || len(config.Storage.Files) != 3 ||
		string(config.Passwd.Users[0].SSHAuthorizedKeys[0]) != "existing-key" ||
		*config.Systemd.Units[0].Contents != "[Service]\nType=oneshot\nExecStart=/prepare" {
		t.Fatal("full Ignition transform changed the installer configuration")
	}
	if _, err := bootstrap.AddIgnition(raw); err == nil {
		t.Fatal("accepted duplicate preparation assets")
	}
}

func TestAddIgnitionRejectsUnsafeInput(t *testing.T) {
	for _, test := range []struct{ name, source string }{
		{"invalid JSON", `invalid`},
		{"missing Ignition", `{}`},
		{"unsupported Ignition", `{"ignition":{"version":"2.2.0"}}`},
		{"missing systemd", `{"ignition":{"version":"3.2.0"}}`},
		{"missing service", `{"ignition":{"version":"3.2.0"},"systemd":{"units":[]}}`},
		{"remote merge", strings.Replace(completeConfig, `"version":"3.2.0"`, `"version":"3.2.0","config":{"merge":[{"source":"https://example.com/remote.ign"}]}`, 1)},
		{"remote replace", strings.Replace(completeConfig, `"version":"3.2.0"`, `"version":"3.2.0","config":{"replace":{"source":"https://example.com/remote.ign"}}`, 1)},
		{"duplicate service", strings.Replace(completeConfig, `"units":[`, `"units":[{"name":"install-rhcos-and-restore-seed.service","contents":"[Service]\nType=oneshot"},`, 1)},
		{"masked service", strings.Replace(completeConfig, `"name":"install-rhcos-and-restore-seed.service"`, `"name":"install-rhcos-and-restore-seed.service","mask":true`, 1)},
		{"invalid unit", strings.Replace(completeConfig, `"units":[`, `"units":[null,`, 1)},
		{"existing bootstrap", strings.Replace(completeConfig, `"units":[`, `"units":[{"name":"ibi-preparation-bootstrap.service"},`, 1)},
		{"existing failure unit", strings.Replace(completeConfig, `"units":[`, `"units":[{"name":"ibi-preparation-failed.service"},`, 1)},
		{"agent collision", strings.Replace(completeConfig, "/var/tmp/original", agentPath, 1)},
		{"drop-in collision", strings.Replace(completeConfig, "/var/tmp/original", dropinPath, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if raw, err := bootstrap.AddIgnition([]byte(test.source)); err == nil || raw != nil {
				t.Fatal("accepted unsafe or ambiguous Ignition")
			}
		})
	}
}

func TestAddIgnitionRequiresForegroundCompletion(t *testing.T) {
	for _, test := range []struct {
		name, contents, dropins string
		valid                   bool
	}{
		{name: "oneshot", contents: "[Service]\nType=oneshot\nExecStart=/prepare", valid: true},
		{name: "implicit simple", contents: "[Service]\nExecStart=/prepare"},
		{name: "simple", contents: "[Service]\nType=simple\nExecStart=/prepare"},
		{name: "later exec override", contents: "[Service]\nType=oneshot", dropins: `[{"name":"99-custom.conf","contents":"[Service]\nType=exec"}]`},
		{name: "oneshot override", contents: "[Service]\nType=simple", dropins: `[{"name":"99-custom.conf","contents":"[Service]\nType=oneshot"}]`, valid: true},
		{name: "sorted overrides", contents: "[Service]\nType=simple", dropins: `[{"name":"99-last.conf","contents":"[Service]\nType=oneshot"},{"name":"00-first.conf","contents":"[Service]\nType=exec"}]`, valid: true},
		{name: "reserved drop-in", contents: "[Service]\nType=oneshot", dropins: `[{"name":"20-ibi-preparation.conf"}]`},
		{name: "duplicate drop-in", contents: "[Service]\nType=oneshot", dropins: `[{"name":"custom.conf"},{"name":"custom.conf"}]`},
		{name: "invalid drop-in", contents: "[Service]\nType=oneshot", dropins: `[null]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := map[string]any{"name": installService, "contents": test.contents}
			if test.dropins != "" {
				var dropins []any
				if err := json.Unmarshal([]byte(test.dropins), &dropins); err != nil {
					t.Fatal(err)
				}
				service["dropins"] = dropins
			}
			input, err := json.Marshal(map[string]any{"ignition": map[string]any{"version": "3.2.0"}, "systemd": map[string]any{"units": []any{service}}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = bootstrap.AddIgnition(input)
			if (err == nil) != test.valid {
				t.Fatalf("valid=%v, got %v", test.valid, err)
			}
		})
	}
}
