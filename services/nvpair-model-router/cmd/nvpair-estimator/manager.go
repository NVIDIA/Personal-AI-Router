// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"

	"nvpair-latency-prediction/estimator"
	"nvpair-shared/applog"
)

// Version is stamped at build time via -ldflags "-X main.Version=...".
var Version = "dev"

// ReadyParams is the payload of the startup "ready" notification.
type ReadyParams struct {
	Version string `json:"version"`
}

// Manager reads the broker's notifications and hands them to the estimator. It
// speaks only to its parent (the broker) over the codec: it consumes the node,
// telemetry and workload notifications the scheduler also receives, and emits
// no request of its own.
type Manager struct {
	codec  *Codec
	server *estimator.Server
	cancel context.CancelFunc
}

func newManager(codec *Codec, server *estimator.Server) *Manager {
	return &Manager{codec: codec, server: server}
}

// Run emits the ready notification and drives the read loop until the parent
// closes the pipe (stdin EOF) or a shutdown is requested.
func (m *Manager) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	defer cancel()

	if err := m.codec.Notify("ready", ReadyParams{Version: Version}); err != nil {
		return fmt.Errorf("failed to send ready notification: %w", err)
	}
	return m.readLoop(ctx)
}

func (m *Manager) readLoop(ctx context.Context) error {
	for {
		msg, err := m.codec.Read()
		if err != nil {
			if err == io.EOF || ctx.Err() != nil {
				return nil
			}
			log.Printf("JSON-RPC read error: %v", err)
			continue
		}
		m.handleMessage(msg)
		if ctx.Err() != nil {
			return nil
		}
	}
}

func (m *Manager) handleMessage(msg *Message) {
	if msg.Method == applog.SetLevelMethod {
		resolved, err := applog.HandleSetLevelParams(msg.Params)
		if msg.IsRequest() {
			if err != nil {
				m.codec.RespondError(msg.ID, -32602, err.Error())
				return
			}
			m.codec.Respond(msg.ID, map[string]string{"level": resolved})
		}
		if err != nil {
			slog.Warn("log/set-level rejected", "err", err)
		} else {
			slog.Info("log level changed", "level", resolved)
		}
		return
	}

	if msg.IsRequest() {
		switch msg.Method {
		case "shutdown":
			if err := m.codec.Respond(msg.ID, nil); err != nil {
				log.Printf("failed to respond to shutdown: %v", err)
			}
			log.Println("shutdown requested via JSON-RPC")
			m.cancel()
		default:
			if err := m.codec.RespondError(msg.ID, -32601, fmt.Sprintf("method not found: %s", msg.Method)); err != nil {
				log.Printf("failed to send error response: %v", err)
			}
		}
		return
	}
	if !msg.IsNotification() {
		return
	}
	if err := m.server.ApplyNotification(msg.Method, msg.Params); err != nil {
		slog.Warn("notification could not be read", "method", msg.Method, "error", err)
	}
}
