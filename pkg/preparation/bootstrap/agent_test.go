// Copyright 2026 Red Hat, Inc.
// SPDX-License-Identifier: Apache-2.0

package bootstrap_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openshift/image-based-install-operator/pkg/preparation/bootstrap"
)

func TestGuestBootstrapGatesPreparation(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("requires jq")
	}
	raw, err := bootstrap.IgnitionOverride()
	if err != nil {
		t.Fatal(err)
	}
	agent := fileContents(t, decodeConfig(t, raw), agentPath, 0755)
	for _, test := range []struct {
		name, network, serviceType string
		version, systemctlExit     int
		expired, invalidManifest   bool
		applyFails, onlineFails    bool
		wantApply, wantOnline      bool
		wantSuccess                bool
	}{
		{name: "static networking", network: "interfaces: []\n", wantApply: true, wantOnline: true, wantSuccess: true},
		{name: "DHCP", wantOnline: true, wantSuccess: true},
		{name: "whitespace networking", network: " \n", wantOnline: true, wantSuccess: true},
		{name: "incompatible protocol", version: bootstrap.ProtocolVersion + 1},
		{name: "expired attempt", expired: true},
		{name: "simple service", serviceType: "simple"},
		{name: "service unavailable", systemctlExit: 1},
		{name: "invalid manifest", invalidManifest: true},
		{name: "network apply fails", network: "interfaces: []\n", applyFails: true, wantApply: true},
		{name: "network offline", onlineFails: true, wantOnline: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			media, runtimeDir, bin := filepath.Join(dir, "input"), filepath.Join(dir, "runtime"), filepath.Join(dir, "bin")
			for _, path := range []string{filepath.Join(media, "ibi-preparation"), filepath.Join(media, "cluster-configuration"), bin} {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			version := test.version
			if version == 0 {
				version = bootstrap.ProtocolVersion
			}
			deadline := time.Now().Add(time.Hour)
			if test.expired {
				deadline = time.Now().Add(-time.Hour)
			}
			payload, err := json.Marshal(map[string]any{
				"version": version, "hostUID": "host-uid", "attemptID": "attempt",
				"callbackURL": "https://hub.example.com/callback", "token": strings.Repeat("x", 32), "deadline": deadline,
			})
			if err != nil {
				t.Fatal(err)
			}
			manifestVersion := 1
			if test.invalidManifest {
				manifestVersion = 2
			}
			manifest, err := json.Marshal(map[string]any{"api_version": manifestVersion, "raw_nm_state_config": test.network})
			if err != nil {
				t.Fatal(err)
			}
			write := func(path string, contents []byte) {
				t.Helper()
				if writeErr := os.WriteFile(path, contents, 0700); writeErr != nil {
					t.Fatal(writeErr)
				}
			}
			write(filepath.Join(media, "ibi-preparation/config.json"), payload)
			write(filepath.Join(media, "cluster-configuration/manifest.json"), manifest)
			write(filepath.Join(bin, "agent"), agent)
			// Replace hardware/network commands; run the exported agent itself.
			fakeCommand := []byte(`#!/bin/bash
set -eu
command=${0##*/}
printf '%s\n' "$command" >> "$TEST_TRACE"
case $command in
mount) cp -R "$TEST_MEDIA/." "${@: -1}/" ;;
systemctl) printf '%s\n' "$TEST_SERVICE_TYPE"; exit "$TEST_SYSTEMCTL_EXIT" ;;
nmstatectl) exit "$TEST_APPLY_EXIT" ;;
nm-online) exit "$TEST_ONLINE_EXIT" ;;
esac
`)
			for _, name := range []string{"mount", "umount", "udevadm", "systemctl", "nmstatectl", "nm-online"} {
				write(filepath.Join(bin, name), fakeCommand)
			}
			serviceType := test.serviceType
			if serviceType == "" {
				serviceType = "oneshot"
			}
			exitCode := func(fail bool) string {
				if fail {
					return "1"
				}
				return "0"
			}
			// Only fake the device test. No root privileges or real mount is needed.
			// The [[ -b ]] polling loop is bounded and its sleep is bypassed here.
			harness := `test() {
  if [[ $# == 2 && $1 == -b && $2 == /dev/disk/by-label/cluster-config ]]; then return 0; fi
  builtin test "$@"
}
sleep() { :; }
source "$TEST_AGENT" bootstrap
`
			command := exec.CommandContext(t.Context(), "bash")
			command.Stdin = strings.NewReader(harness)
			command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "IBI_PREPARATION_RUNTIME_DIR="+runtimeDir,
				"TEST_AGENT="+filepath.Join(bin, "agent"), "TEST_MEDIA="+media, "TEST_TRACE="+filepath.Join(dir, "trace"), "TEST_SERVICE_TYPE="+serviceType,
				"TEST_SYSTEMCTL_EXIT="+exitCode(test.systemctlExit != 0), "TEST_APPLY_EXIT="+exitCode(test.applyFails), "TEST_ONLINE_EXIT="+exitCode(test.onlineFails))
			output, runErr := command.CombinedOutput()
			if (runErr == nil) != test.wantSuccess {
				t.Fatalf("success=%v: %v: %s", test.wantSuccess, runErr, output)
			}
			trace, err := os.ReadFile(filepath.Join(dir, "trace"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(trace), "nmstatectl\n") != test.wantApply || strings.Contains(string(trace), "nm-online\n") != test.wantOnline {
				t.Fatalf("unexpected networking operations: %s", trace)
			}
			if !strings.HasSuffix(string(trace), "umount\n") {
				t.Fatalf("configuration media was not unmounted: %s", trace)
			}
			if test.wantSuccess {
				info, err := os.Stat(filepath.Join(runtimeDir, "config.json"))
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("per-attempt credentials are not private")
				}
				data, err := os.ReadFile(filepath.Join(runtimeDir, "network.yaml"))
				if err != nil || string(data) != test.network+"\n" {
					t.Fatal("configuration ISO networking was not preserved")
				}
			}
		})
	}
}
