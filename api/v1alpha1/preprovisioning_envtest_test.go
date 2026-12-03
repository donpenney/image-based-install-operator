// Copyright 2026 Red Hat, Inc.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

func TestPreparationGateAdmissionAndCRD(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("requires local envtest binaries in KUBEBUILDER_ASSETS")
	}
	g := NewWithT(t)
	environment := &envtest.Environment{BinaryAssetsDirectory: assets, UseExistingCluster: ptr.To(false),
		CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{Paths: []string{filepath.Join("..", "..", "config", "webhook", "manifests.yaml")}},
	}
	config, err := environment.Start()
	g.Expect(err).ToNot(HaveOccurred())
	t.Cleanup(func() { g.Expect(environment.Stop()).To(Succeed()) })
	scheme := runtime.NewScheme()
	g.Expect(AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	options := &environment.WebhookInstallOptions
	manager, err := ctrl.NewManager(config, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"},
		WebhookServer: webhook.NewServer(webhook.Options{Host: options.LocalServingHost, Port: options.LocalServingPort, CertDir: options.LocalServingCertDir}),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect((&ImageClusterInstall{}).SetupWebhookWithManager(manager)).To(Succeed())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- manager.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case managerErr := <-done:
			g.Expect(managerErr).ToNot(HaveOccurred())
		case <-time.After(15 * time.Second):
			t.Error("webhook manager did not stop")
		}
	})
	c, err := client.New(config, client.Options{Scheme: scheme})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "preparation-admission"}})).To(Succeed())
	pending := &ImageClusterInstall{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "preparation-admission", Annotations: map[string]string{PreparationRequiredAnnotation: "true"}},
		Spec: ImageClusterInstallSpec{Hostname: "target.example.com", ImageSetRef: hivev1.ClusterImageSetReference{Name: "release"}},
	}
	g.Eventually(func() error { return c.Create(ctx, pending.DeepCopy(), client.DryRunAll) }, 15*time.Second, 100*time.Millisecond).Should(Succeed())
	invalid := pending.DeepCopy()
	invalid.Annotations[PreparationRequiredAnnotation] = "false"
	g.Expect(c.Create(ctx, invalid, client.DryRunAll)).To(MatchError(ContainSubstring(PreparationRequiredAnnotation + " must be true when present")))
	configured := pending.DeepCopy()
	configured.Spec.PreProvisioning = &PreProvisioningSpec{ISOURL: "https://iso.example.com/live.iso", ISODigest: "sha256:" + strings.Repeat("a", 64)}
	g.Expect(c.Create(ctx, configured, client.DryRunAll)).To(MatchError(ContainSubstring("expectedHostUID")))
	configured.Spec.PreProvisioning.ExpectedHostUID = "allocated-host-uid"
	g.Expect(c.Create(ctx, configured, &client.CreateOptions{DryRun: []string{metav1.DryRunAll}, Raw: &metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict}})).To(Succeed())
	// A real write verifies that the installed generated schema retains the
	// identity; a dry-run admission success alone would miss field pruning.
	configured.UID, configured.ResourceVersion = "", ""
	g.Expect(c.Create(ctx, configured)).To(Succeed())
	actual := &ImageClusterInstall{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(configured), actual)).To(Succeed())
	g.Expect(actual.Spec.PreProvisioning.ExpectedHostUID).To(Equal(configured.Spec.PreProvisioning.ExpectedHostUID))
}
