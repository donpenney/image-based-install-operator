package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/kelseyhightower/envconfig"
	configv1 "github.com/openshift/api/config/v1"
	configclientset "github.com/openshift/client-go/config/clientset/versioned"
	crtls "github.com/openshift/controller-runtime-common/pkg/tls"
	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/openshift/image-based-install-operator/api/v1alpha1"
	"github.com/openshift/image-based-install-operator/internal/imageserver"
	"github.com/openshift/image-based-install-operator/internal/preparation"
	"github.com/openshift/image-based-install-operator/internal/tlsconfig"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

type serverOptions struct {
	PreparationPort          string `envconfig:"PREPARATION_PORT"`
	PreparationHTTPSKeyFile  string `envconfig:"PREPARATION_HTTPS_KEY_FILE"`
	PreparationHTTPSCertFile string `envconfig:"PREPARATION_HTTPS_CERT_FILE"`
	DataDir                  string `envconfig:"DATA_DIR" default:"/data"`
	Port                     string `envconfig:"PORT" default:"8000"`
	HTTPSKeyFile             string `envconfig:"HTTPS_KEY_FILE"`
	HTTPSCertFile            string `envconfig:"HTTPS_CERT_FILE"`
}

var Options serverOptions

func main() {
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := logrus.New()
	log.SetReportCaller(true)

	if err := envconfig.Process("fileserver", &Options); err != nil {
		log.Fatalf("Failed to process config: %s", err)
	}

	workDir := filepath.Join(Options.DataDir, "iso-workdir")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		log.Fatalf("Failed to create work dir: %s", err)
	}

	s := &imageserver.Handler{
		Log:        log,
		WorkDir:    workDir,
		ConfigsDir: filepath.Join(Options.DataDir, "namespaces"),
	}
	imageMux := http.NewServeMux()
	imageMux.Handle("/images/", s)
	server := &http.Server{
		Addr:              fmt.Sprintf(":%s", Options.Port),
		Handler:           imageMux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	preparationServer, preparationErr := newPreparationServer(Options, imageMux, func() (client.Client, error) {
		restConfig, err := ctrl.GetConfig()
		if err != nil {
			return nil, err
		}
		return client.New(restConfig, client.Options{Scheme: preparationScheme()})
	})
	if preparationErr != nil {
		log.Fatal(preparationErr)
	}

	watchCtx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()
	tlsProfileChanged := make(chan struct{}, 1)

	go func() {
		var err error
		if Options.HTTPSKeyFile != "" && Options.HTTPSCertFile != "" {
			var tlsResult tlsconfig.TLSConfigResult
			log.Infof("Starting https handler on %s...", server.Addr)

			restCfg := ctrl.GetConfigOrDie()
			tlsResult, err = tlsconfig.ResolveTLSConfig(context.Background(), restCfg)
			if err != nil {
				log.WithError(err).Fatal("unable to configure HTTPS TLS")
				os.Exit(1)
			}
			log.Infof("TLS adherence: %v, TLS profile: %v", tlsResult.TLSAdherencePolicy, tlsResult.TLSProfileSpec)
			go watchAndExitOnTLSChange(watchCtx, log, configclientset.NewForConfigOrDie(restCfg), tlsResult, tlsProfileChanged)

			if tlsResult.TLSConfig != nil {
				server.TLSConfig = &tls.Config{}
				tlsResult.TLSConfig(server.TLSConfig)
			}
			if preparationServer != nil {
				preparationServer.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
				if server.TLSConfig != nil {
					preparationServer.TLSConfig = server.TLSConfig.Clone()
				}
				go func() {
					if listenErr := preparationServer.ListenAndServeTLS(Options.PreparationHTTPSCertFile, Options.PreparationHTTPSKeyFile); listenErr != nil && listenErr != http.ErrServerClosed {
						log.WithError(listenErr).Fatal("Preparation listener closed")
					}
				}()
			}
			err = server.ListenAndServeTLS(Options.HTTPSCertFile, Options.HTTPSKeyFile)
		} else {
			log.Infof("Starting http handler on %s...", server.Addr)
			err = server.ListenAndServe()
		}

		if err != http.ErrServerClosed {
			log.WithError(err).Fatalf("HTTP listener closed: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case <-sigCh:
	case <-tlsProfileChanged:
		log.Info("initiating graceful shutdown after cluster TLS configuration change")
	}
	watchCancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	if preparationServer != nil {
		if err := preparationServer.Shutdown(shutdownCtx); err != nil {
			log.WithError(err).Error("Preparation listener shutdown failed")
			_ = preparationServer.Close()
		}
	}
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.WithError(err).Error("shutdown failed")
		if err := server.Close(); err != nil {
			log.WithError(err).Fatal("emergency shutdown failed")
		}
	} else {
		log.Info("server terminated gracefully")
	}
}

func preparationScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	return scheme
}

// A disabled listener must not require callback certificates, Kubernetes
// credentials or preparation handlers for ordinary image serving to work.
func newPreparationServer(options serverOptions, imageMux *http.ServeMux, newClient func() (client.Client, error)) (*http.Server, error) {
	if options.PreparationPort == "" {
		return nil, nil
	}
	port, err := strconv.Atoi(options.PreparationPort)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid preparation listener port %q", options.PreparationPort)
	}
	imagePort, _ := strconv.Atoi(options.Port)
	if port == imagePort {
		return nil, fmt.Errorf("preparation and image listeners must use different ports")
	}
	if options.PreparationHTTPSKeyFile == "" || options.PreparationHTTPSCertFile == "" || options.HTTPSKeyFile == "" || options.HTTPSCertFile == "" {
		return nil, fmt.Errorf("preparation requires HTTPS certificates on both listeners")
	}
	apiClient, err := newClient()
	if err != nil {
		return nil, fmt.Errorf("create preparation API client: %w", err)
	}
	handler := &preparation.Handler{Client: apiClient, DataDir: options.DataDir}
	imageMux.Handle("/preparation-images/", handler.ImageMux())
	return &http.Server{
		Addr:              ":" + options.PreparationPort,
		Handler:           handler.CallbackMux(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    8192,
	}, nil
}

func watchAndExitOnTLSChange(ctx context.Context, log *logrus.Logger, configClient configclientset.Interface, current tlsconfig.TLSConfigResult, requestShutdown chan<- struct{}) {
	defer requestGracefulShutdown(requestShutdown)
	w, err := configClient.ConfigV1().APIServers().Watch(ctx, metav1.ListOptions{
		FieldSelector: "metadata.name=cluster",
	})
	if err != nil {
		log.WithError(err).Error("failed to watch the APIServer")
		return
	}
	defer w.Stop()

	for event := range w.ResultChan() {
		if event.Type != watch.Modified {
			continue
		}
		updated, ok := event.Object.(*configv1.APIServer)
		if !ok {
			continue
		}

		if current.TLSAdherencePolicy != updated.Spec.TLSAdherence {
			log.Infof("TLS adherence policy has changed, shutting down to reload, oldPolicy: %v, newPolicy: %v",
				current.TLSAdherencePolicy, updated.Spec.TLSAdherence)
			return
		}

		profile, err := crtls.GetTLSProfileSpec(updated.Spec.TLSSecurityProfile)
		if err != nil {
			log.WithError(err).Error("failed to load TLS profile spec after APIServer update, ignoring")
			continue
		}
		if !equality.Semantic.DeepEqual(current.TLSProfileSpec, profile) {
			log.Infof("TLS profile has changed, shutting down to reload, oldProfile: %v, newProfile: %v",
				current.TLSProfileSpec, profile)
			return
		}
	}

	log.Info("watch on APIServer exited")
}

func requestGracefulShutdown(requestShutdownChannel chan<- struct{}) {
	requestShutdownChannel <- struct{}{}
}
