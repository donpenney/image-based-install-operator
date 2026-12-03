// Copyright 2026 Red Hat, Inc.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"strings"
	"testing"
	"time"

	hivev1 "github.com/openshift/hive/apis/hive/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPreProvisioningValidation(t *testing.T) {
	valid := PreProvisioningSpec{ISOURL: "https://iso.example.com/live.iso", ISODigest: "sha256:" + strings.Repeat("a", 64)}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*PreProvisioningSpec)
	}{
		{"missing digest", func(p *PreProvisioningSpec) { p.ISODigest = "" }},
		{"HTTP URL", func(p *PreProvisioningSpec) { p.ISOURL = "http://iso.example.com/live.iso" }},
		{"URL credentials", func(p *PreProvisioningSpec) { p.ISOURL = "https://user:password@iso.example.com/live.iso" }},
		{"negative retries", func(p *PreProvisioningSpec) { p.MaxRetries = -1 }},
		{"unbounded retries", func(p *PreProvisioningSpec) { p.MaxRetries = 11 }},
		{"zero timeout", func(p *PreProvisioningSpec) { p.Timeout = &metav1.Duration{} }},
		{"negative backoff", func(p *PreProvisioningSpec) { p.RetryBackoff = &metav1.Duration{Duration: -time.Second} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := valid
			tc.change(&copy)
			if err := copy.Validate(); err == nil {
				t.Fatal("accepted invalid preparation inputs")
			}
		})
	}
}
func TestPreProvisioningFreezesSpecBeforeNormalBoot(t *testing.T) {
	old := &ImageClusterInstall{Spec: ImageClusterInstallSpec{PreProvisioning: &PreProvisioningSpec{ISOURL: "https://iso.example.com/first.iso", ISODigest: "sha256:" + strings.Repeat("a", 64)}}, Status: ImageClusterInstallStatus{PreProvisioning: &PreProvisioningStatus{Phase: PreparationArtifacts}}}
	updated := old.DeepCopy()
	updated.Spec.PreProvisioning.ISOURL = "https://iso.example.com/second.iso"
	if old.Spec.PreProvisioning.ISOURL == updated.Spec.PreProvisioning.ISOURL {
		t.Fatal("deepcopy did not isolate the preparation configuration")
	}
	if _, err := updated.ValidateUpdate(old); err == nil {
		t.Fatal("allowed changing the claimed preparation configuration")
	}
	updated = old.DeepCopy()
	updated.Spec.PreProvisioning = nil
	if _, err := updated.ValidateUpdate(old); err == nil {
		t.Fatal("allowed disabling preparation after an attempt started")
	}
}

func TestPreparationGateAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ImageClusterInstall, *ImageClusterInstall)
		reject bool
	}{
		{name: "waiting creation"},
		{name: "ordinary creation", change: func(_, next *ImageClusterInstall) { next.Annotations = nil }},
		{name: "false marker", change: func(_, next *ImageClusterInstall) { next.Annotations[PreparationRequiredAnnotation] = "false" }, reject: true},
		{name: "empty marker", change: func(_, next *ImageClusterInstall) { next.Annotations[PreparationRequiredAnnotation] = "" }, reject: true},
		{name: "removed marker", change: func(_, next *ImageClusterInstall) { next.Annotations = nil }, reject: true},
		{name: "complete configuration", change: func(_, next *ImageClusterInstall) {
			next.Spec.PreProvisioning = &PreProvisioningSpec{ExpectedHostUID: "host-uid", ISOURL: "https://iso.example.com/live.iso", ISODigest: "sha256:" + strings.Repeat("a", 64)}
		}},
		{name: "metadata after preparation starts", change: func(old, next *ImageClusterInstall) {
			old.Status.PreProvisioning = &PreProvisioningStatus{Phase: PreparationArtifacts}
			next.Status = *old.Status.DeepCopy()
			next.Labels = map[string]string{"example.com/note": "updated"}
		}},
		{name: "configuration changed after preparation starts", change: func(old, next *ImageClusterInstall) {
			old.Status.PreProvisioning = &PreProvisioningStatus{Phase: PreparationArtifacts}
			next.Spec.PreProvisioning = &PreProvisioningSpec{ISOURL: "https://iso.example.com/live.iso", ISODigest: "sha256:" + strings.Repeat("a", 64)}
		}, reject: true},
		{name: "late marker after disk boot", change: func(old, _ *ImageClusterInstall) {
			old.Annotations = nil
			old.Status.BootTime = metav1.Now()
		}, reject: true},
		{name: "late preparation marker", change: func(old, _ *ImageClusterInstall) {
			old.Annotations = nil
			old.Status.BareMetalHostRef = &BareMetalHostReference{Name: "host", Namespace: "inventory"}
		}, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := &ImageClusterInstall{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{PreparationRequiredAnnotation: "true"}}, Spec: ImageClusterInstallSpec{Hostname: "cluster.example.com"}}
			next := old.DeepCopy()
			if tc.change != nil {
				tc.change(old, next)
			}
			var err error
			switch tc.name {
			case "waiting creation", "ordinary creation", "false marker", "empty marker":
				_, err = next.ValidateCreate()
			default:
				_, err = next.ValidateUpdate(old)
			}
			if (err != nil) != tc.reject {
				t.Fatalf("rejection = %t, want %t; error: %v", err != nil, tc.reject, err)
			}
		})
	}
}

func TestPreparationIntentSurvivesMarkerRemoval(t *testing.T) {
	for _, tc := range []struct {
		name     string
		instance ImageClusterInstall
		required bool
	}{
		{name: "ordinary", required: false},
		{name: "marker", instance: ImageClusterInstall{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{PreparationRequiredAnnotation: "true"}}}, required: true},
		{name: "configuration", instance: ImageClusterInstall{Spec: ImageClusterInstallSpec{PreProvisioning: &PreProvisioningSpec{}}}, required: true},
		{name: "attempt", instance: ImageClusterInstall{Status: ImageClusterInstallStatus{PreProvisioning: &PreProvisioningStatus{}}}, required: true},
		{name: "recorded wait", instance: ImageClusterInstall{Status: ImageClusterInstallStatus{Conditions: []hivev1.ClusterInstallCondition{{Type: PreProvisioningCompleted, Status: corev1.ConditionFalse, Reason: PreparationConfigurationPendingReason}}}}, required: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.instance.RequiresPreparation(); got != tc.required {
				t.Fatalf("requires preparation = %t, want %t", got, tc.required)
			}
		})
	}
}
