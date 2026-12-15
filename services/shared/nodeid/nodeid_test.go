// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodeid

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolve_MintsAndPersists(t *testing.T) {
	base := t.TempDir()
	first := Resolve(base)
	assert.NotEqual(t, "", first, "Resolve returned empty UUID")
	require.FileExists(t, filepath.Join(base, "node-id.json"), "node-id.json not persisted")
	// A second resolve must return the same persisted UUID.
	assert.Equal(t, first, Resolve(base), "Resolve not stable")
}

func TestResolve_PrefersClusterIdentity(t *testing.T) {
	base := t.TempDir()
	clusterDir := filepath.Join(base, "cluster")
	require.NoError(t, os.MkdirAll(clusterDir, 0o700))
	const want = "11111111-2222-4333-8444-555555555555"
	require.NoError(t, os.WriteFile(filepath.Join(clusterDir, "identity.json"),
		[]byte(`{"node_uuid":"`+want+`","created_at":1}`), 0o600))
	assert.Equal(t, want, Resolve(base))
	// It should not have written its own node-id.json when reusing the
	// cluster identity.
	_, err := os.Stat(filepath.Join(base, "node-id.json"))
	assert.ErrorIs(t, err, os.ErrNotExist, "node-id.json should not exist when cluster identity is present")
}

func TestResolve_StillReturnsAUUIDAndWarnsWhenTheIdentityCannotBeSaved(t *testing.T) {
	// The config directory exists, but a directory sits where persist stages
	// node-id.json.tmp, so writing the identity fails on every platform and for
	// every user: no file can be written over a directory. A read-only config
	// directory would not do: Windows ignores the read-only attribute when files
	// are created inside a directory, and root bypasses directory permissions,
	// so the save would succeed and there would be no failed write to report.
	base := t.TempDir()
	idPath := filepath.Join(base, "node-id.json")
	require.NoError(t, os.Mkdir(idPath+".tmp", 0o700))

	handler := &capturingHandler{}
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	uuid := Resolve(base)

	assert.NotEqual(t, "", uuid, "a UUID that could not be saved is still usable for this run")

	warning := handler.recordAt(slog.LevelWarn)
	require.NotNil(t, warning, "Resolve must warn when the identity it minted could not be saved")
	assert.Contains(t, warning.Message, "node identity could not be persisted",
		"the warning must say what failed, not just that something did")

	var loggedPath, loggedErr string
	warning.Attrs(func(attr slog.Attr) bool {
		switch attr.Key {
		case "path":
			loggedPath = attr.Value.String()
		case "err":
			loggedErr = attr.Value.String()
		}
		return true
	})
	assert.Equal(t, idPath, loggedPath, "the warning must name the file it could not write")
	assert.NotEmpty(t, loggedErr, "the warning must carry the I/O error")
}

func TestResolve_PersistedIdentityLogsNoWarning(t *testing.T) {
	// The warning is about the write that failed, not about minting in general. A
	// first start that saves cleanly has a stable identity, so there is nothing
	// to report: warning anyway would point at a disk that is fine and train
	// whoever reads the log to ignore the one warning that matters. Only the level
	// is pinned. A benign notice on this path, such as "minted new node identity"
	// at Info level, would be a reasonable addition, so this test must not forbid
	// it — forbidding every record would be rejected for the wrong reason later.
	base := t.TempDir()

	handler := &capturingHandler{}
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	uuid := Resolve(base)

	require.NotEqual(t, "", uuid, "Resolve returned empty UUID")
	require.FileExists(t, filepath.Join(base, "node-id.json"), "node-id.json not persisted")

	var problems []string
	for _, record := range handler.records {
		if record.Level >= slog.LevelWarn {
			problems = append(problems, record.Level.String()+": "+record.Message)
		}
	}
	assert.Empty(t, problems, "a saved identity is not a problem, so nothing at warning level or above may be logged")
}

// capturingHandler keeps every record it is handed so a test can assert what a
// call logged. The package has no shared slog test helper yet, so this file
// owns the one it needs. records has no mutex, so a handler instance belongs
// to one test: it is not safe for t.Parallel(), which would let a second test
// log through the process-wide default logger while the first reads them. The
// package has no parallel tests today.
type capturingHandler struct {
	records []slog.Record
}

func (*capturingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *capturingHandler) Handle(_ context.Context, record slog.Record) error {
	h.records = append(h.records, record.Clone())
	return nil
}

func (h *capturingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *capturingHandler) WithGroup(string) slog.Handler { return h }

// recordAt returns the first record logged at level, or nil when nothing was.
func (h *capturingHandler) recordAt(level slog.Level) *slog.Record {
	for i := range h.records {
		if h.records[i].Level == level {
			return &h.records[i]
		}
	}
	return nil
}

func TestIsCanonicalUUID_RejectsNonCanonicalForms(t *testing.T) {
	cases := []struct {
		name string
		id   string
		want bool
	}{
		{"lowercase v4", "11111111-1111-4111-8111-111111111111", true},
		{"uppercase hex", "AAAAAAAA-1111-4111-8111-111111111111", false},
		{"safe opaque name", "peer.name-1", false},
		{"empty", "", false},
		{"missing hyphens", "11111111111141118111111111111111", false},
		{"braced", "{11111111-1111-4111-8111-111111111111}", false},
		{"trailing newline", "11111111-1111-4111-8111-111111111111\n", false},
		{"traversal", "../11111111-1111-4111-8111-1111111111", false},
		{"non-hex digit", "g1111111-1111-4111-8111-111111111111", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsCanonicalUUID(tc.id))
		})
	}
}

// An earlier build accepted any node-id.json value. Resolve must replace a
// non-canonical one, once, so every process that resolves the identity before
// the cluster manager runs gets the value the cluster manager will adopt.
func TestResolve_ReplacesNonCanonicalStoredID(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(base, "node-id.json"),
		[]byte(`{"node_uuid":"peer.name-1"}`), 0o600), "write legacy node id")

	first := Resolve(base)

	assert.True(t, IsCanonicalUUID(first), "Resolve returned %q", first)
	assert.Equal(t, first, Resolve(base), "replacement was not persisted")
}
