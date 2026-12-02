// Copyright 2026 Red Hat, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package bootstrap provides the generic live ISO assets for automated IBI
// preparation. ISO builders can pass IgnitionOverride to the OpenShift
// image-based installer, or use AddIgnition on a complete generated Ignition.
// Neither function includes per-host settings or callback credentials; IBI-O
// supplies those through an attempt-specific cluster-config configuration ISO.
//
// ProtocolVersion identifies the supported guest/controller wire contract.
// Consumers should pin this module's revision to fix the asset content, and
// retain the resulting ISO digest independently of the protocol version.
package bootstrap
