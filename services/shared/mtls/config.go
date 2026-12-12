// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package mtls defines the key exchange policy for mutual TLS.
package mtls

import "crypto/tls"

// NewConfig requires hybrid X25519 and ML-KEM-768 key exchange.
// Callers configure their certificates and peer authentication.
func NewConfig() *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	}
}
