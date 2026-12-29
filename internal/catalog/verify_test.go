// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package catalog_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nexus-gateway/internal/catalog"
)

// TestCosignVerifier_Args checks the command line with a fake cosign on the PATH.
func TestCosignVerifier_Args(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cosign"),
		[]byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ARGS_FILE\"\n"), 0o755))
	t.Setenv("PATH", dir)
	t.Setenv("ARGS_FILE", argsFile)

	for name, tc := range map[string]struct {
		v    catalog.CosignVerifier
		want []string
	}{
		"keyed": {
			catalog.CosignVerifier{KeyPath: "k.pub"},
			[]string{"verify", "--key", "k.pub", "img"},
		},
		"keyless": {
			catalog.CosignVerifier{Identity: "id", OIDCIssuer: "iss"},
			[]string{"verify", "--certificate-identity", "id", "--certificate-oidc-issuer", "iss", "img"},
		},
		"keyless with calling repository": {
			catalog.CosignVerifier{Identity: "id", OIDCIssuer: "iss", GitHubRepository: "org/repo"},
			[]string{"verify", "--certificate-identity", "id", "--certificate-oidc-issuer", "iss",
				"--certificate-github-workflow-repository", "org/repo", "img"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, tc.v.Verify(context.Background(), "img"))
			got, err := os.ReadFile(argsFile)
			require.NoError(t, err)
			assert.Equal(t, tc.want, strings.Split(strings.TrimSpace(string(got)), "\n"))
		})
	}
}
