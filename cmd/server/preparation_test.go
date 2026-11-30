// Copyright 2026 Red Hat, Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestDisabledPreparationPreservesOrdinaryImageServing(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/images/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	server, err := newPreparationServer(serverOptions{Port: "8000"}, mux, func() (client.Client, error) {
		t.Fatal("disabled preparation tried to access Kubernetes credentials")
		return nil, nil
	})
	if err != nil || server != nil {
		t.Fatalf("disabled preparation required extra configuration: server=%v error=%v", server, err)
	}
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/images/ordinary.iso", http.StatusOK},
		{"/preparation-images/target/config.iso", http.StatusNotFound},
	} {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if response.Code != tc.want {
			t.Fatalf("%s returned %d, want %d", tc.path, response.Code, tc.want)
		}
	}
}

func TestPreparationListenerRejectsInvalidConfigurationBeforeAPIAccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*serverOptions)
	}{
		{"invalid port", func(o *serverOptions) { o.PreparationPort = "not-a-port" }},
		{"port out of range", func(o *serverOptions) { o.PreparationPort = "65536" }},
		{"zero port", func(o *serverOptions) { o.PreparationPort = "0" }},
		{"same listener port", func(o *serverOptions) { o.PreparationPort = "8000" }},
		{"missing callback key", func(o *serverOptions) { o.PreparationHTTPSKeyFile = "" }},
		{"missing callback certificate", func(o *serverOptions) { o.PreparationHTTPSCertFile = "" }},
		{"missing image key", func(o *serverOptions) { o.HTTPSKeyFile = "" }},
		{"missing image certificate", func(o *serverOptions) { o.HTTPSCertFile = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := validPreparationOptions()
			tc.change(&options)
			_, err := newPreparationServer(options, http.NewServeMux(), func() (client.Client, error) {
				t.Fatal("accessed Kubernetes before validating listener configuration")
				return nil, nil
			})
			if err == nil {
				t.Fatal("accepted invalid preparation listener configuration")
			}
		})
	}
}

func validPreparationOptions() serverOptions {
	return serverOptions{Port: "8000", PreparationPort: "8444", HTTPSKeyFile: "image.key", HTTPSCertFile: "image.crt", PreparationHTTPSKeyFile: "callback.key", PreparationHTTPSCertFile: "callback.crt"}
}

func TestPreparationListenerPropagatesAPIClientFailure(t *testing.T) {
	want := errors.New("Kubernetes credentials unavailable")
	_, err := newPreparationServer(validPreparationOptions(), http.NewServeMux(), func() (client.Client, error) {
		return nil, want
	})
	if !errors.Is(err, want) {
		t.Fatalf("lost API client failure: %v", err)
	}
}

func TestPreparationListenerKeepsImagesOffCallbackEndpoint(t *testing.T) {
	mux := http.NewServeMux()
	server, err := newPreparationServer(validPreparationOptions(), mux, func() (client.Client, error) {
		return fake.NewClientBuilder().WithScheme(preparationScheme()).Build(), nil
	})
	if err != nil || server == nil {
		t.Fatalf("could not enable preparation: server=%v error=%v", server, err)
	}
	if server.Addr != ":8444" {
		t.Fatalf("unexpected callback address %q", server.Addr)
	}
	for _, path := range []string{"/images/normal.iso", "/preparation-images/target/config.iso"} {
		response := httptest.NewRecorder()
		server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound {
			t.Fatalf("callback listener exposes image path %q: HTTP %d", path, response.Code)
		}
	}
	request := httptest.NewRequest(http.MethodPost, "/preparation-callbacks/target/cluster/uid/attempt", strings.NewReader("{}"))
	if _, pattern := server.Handler.(*http.ServeMux).Handler(request); pattern == "" {
		t.Fatal("enabled callback listener has no callback route")
	}
	response := httptest.NewRecorder()
	server.Handler.ServeHTTP(response, request)
	if response.Code == http.StatusOK {
		t.Fatal("unauthenticated callback succeeded")
	}
}
