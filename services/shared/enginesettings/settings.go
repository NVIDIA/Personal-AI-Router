// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package enginesettings is the node-owned engine settings wire contract.
package enginesettings

import "slices"

type Config struct {
	ServerPort int `json:"serverPort"`
	ProxyPort  int `json:"proxyPort"`
	// Arguments and leading environment assignments; excludes the executable
	// and manifest-owned startup subcommand. Snapshot.Format identifies syntax.
	LaunchText  string `json:"launchText"`
	ModelSource string `json:"modelSource,omitempty"`
}

type Request struct {
	NodeID           string `json:"nodeId,omitempty"`
	Engine           string `json:"engine"`
	ExpectedRevision uint64 `json:"expectedRevision"`
	RequestID        string `json:"requestId,omitempty"`
	Settings         Config `json:"settings"`
	Resolution       string `json:"resolution,omitempty"`
	// Format is supplied only when migrating a saved full-command journal.
	Format string `json:"format,omitempty"`
	// Internal preview guard, overwritten by the broker from the authenticated
	// caller. Client input cannot disable the target's local-only CORS policy.
	PreserveCORS bool `json:"preserveCORS,omitempty"`
}

type Snapshot struct {
	NodeID              string            `json:"nodeId"`
	Engine              string            `json:"engine"`
	Revision            uint64            `json:"revision"`
	AppliedRevision     uint64            `json:"appliedRevision"`
	Sequence            uint64            `json:"sequence"`
	Epoch               string            `json:"epoch"`
	Settings            Config            `json:"settings"`
	EffectiveServerPort int               `json:"effectiveServerPort"`
	EffectiveProxyPort  int               `json:"effectiveProxyPort"`
	Running             bool              `json:"running"`
	External            *ExternalInstance `json:"external,omitempty"`
	Adopted             bool              `json:"adopted"`
	Editable            bool              `json:"editable"`
	Reason              string            `json:"reason,omitempty"`
	Format              string            `json:"format"`
	Phase               string            `json:"phase"`
	Error               string            `json:"error,omitempty"`
	RequestID           string            `json:"requestId,omitempty"`
}

// Equal reports whether two snapshots report the same state. Readers need it
// because Snapshot holds a pointer to a value with a slice inside: Go's ==
// compares that pointer, so two decodes of a byte-identical reply are never
// ==. The broker asks whether a reported state changed in order to decide
// whether to notify, and a == there republishes every engine row on every
// refresh for as long as any engine reports an external instance. Sequence
// participates: it is part of what is reported, and an unchanged report
// carries the same one.
func (s Snapshot) Equal(o Snapshot) bool {
	if (s.External == nil) != (o.External == nil) {
		return false
	}
	if s.External != nil && !s.External.Equal(*o.External) {
		return false
	}
	// Compare the rest with == once the pointer is accounted for.
	one, other := s, o
	one.External, other.External = nil, nil
	return one == other
}

// Equal reports whether two engine-recorded instance descriptions say the
// same thing about the same instance.
func (e ExternalInstance) Equal(o ExternalInstance) bool {
	return e.Preset == o.Preset &&
		e.Host == o.Host &&
		e.Port == o.Port &&
		e.Model == o.Model &&
		slices.Equal(e.Args, o.Args) &&
		e.ReadyFile == o.ReadyFile &&
		e.ConfigFile == o.ConfigFile
}

type Conflict struct {
	ServerPort int `json:"serverPort"`
	LaunchPort int `json:"launchPort"`
}

type Preview struct {
	Settings Config            `json:"settings"`
	Revision uint64            `json:"revision"`
	Conflict *Conflict         `json:"conflict,omitempty"`
	Errors   map[string]string `json:"errors,omitempty"`
	Restart  bool              `json:"restart"`
	Rebind   bool              `json:"rebind"`
	// Named to match Runtime's persisted override keys: these carry the same
	// user-supplied launch content, and a log sink redacts them by key. Plain
	// "args"/"env" would collide with every worker-spawn diagnostic.
	Args []string `json:"launch_args"`
	Env  []string `json:"launch_env"`
}

type LaunchState struct {
	Engine        string `json:"engine"`
	ServerPort    int    `json:"serverPort"`
	EffectivePort int    `json:"effectivePort"`
	LaunchText    string `json:"launchText"`
	ModelSource   string `json:"modelSource,omitempty"`
	Running       bool   `json:"running"`
	Adopted       bool   `json:"adopted"`
	Editable      bool   `json:"editable"`
	Reason        string `json:"reason,omitempty"`
	Format        string `json:"format"`
	// External describes the running instance when it was started outside
	// PAIR and adopted, as recorded by the engine's own state files. Display
	// only: PAIR never applies it.
	External *ExternalInstance `json:"external,omitempty"`
}

// ExternalInstance is what the engine's own runtime state says about an
// instance PAIR did not start: the port it actually listens on and the
// launch content the engine recorded for it.
type ExternalInstance struct {
	Preset string `json:"preset,omitempty"`
	Host   string `json:"host,omitempty"`
	Port   int    `json:"port"`
	Model  string `json:"model,omitempty"`
	// Named to match Preview's redact-friendly keys (see Preview.Args).
	Args       []string `json:"launch_args,omitempty"`
	ReadyFile  string   `json:"readyFile,omitempty"`
	ConfigFile string   `json:"configFile,omitempty"`
}

type Configure struct {
	Engine      string `json:"engine"`
	Settings    Config `json:"settings"`
	OperationID string `json:"operationId"`
	Resume      bool   `json:"resume,omitempty"`
}

// Relay is a correlated worker-to-parent request. It never blocks a reader.
type Relay struct {
	ID      string  `json:"id"`
	Method  string  `json:"method"`
	Caller  string  `json:"caller,omitempty"`
	Request Request `json:"request"`
}
