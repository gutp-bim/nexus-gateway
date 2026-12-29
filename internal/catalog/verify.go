// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
)

// Verifier checks that a digest-pinned image reference carries a valid cosign signature.
type Verifier interface {
	Verify(ctx context.Context, imageRef string) error
}

// CosignVerifier calls the cosign CLI to verify the image signature.
//
// Key-based:    set KeyPath to a cosign public key file.
// Keyless OIDC: leave KeyPath empty and set Identity + OIDCIssuer
//               (e.g., Identity = GitHub Actions workflow URL,
//                       OIDCIssuer = "https://token.actions.githubusercontent.com").
type CosignVerifier struct {
	KeyPath    string // path to cosign public key; empty = keyless
	Identity   string // expected certificate identity (keyless only)
	OIDCIssuer string // expected OIDC issuer (keyless only)

	// GitHubRepository is the "owner/name" of the repository whose workflow run signed
	// the image (keyless only); empty = not checked. If Identity is a reusable workflow,
	// it does not tell who called it, so without this any caller is accepted.
	GitHubRepository string
}

func (v CosignVerifier) Verify(ctx context.Context, imageRef string) error {
	args := []string{"verify"}
	if v.KeyPath != "" {
		args = append(args, "--key", v.KeyPath)
	} else {
		if v.Identity != "" {
			args = append(args, "--certificate-identity", v.Identity)
		}
		if v.OIDCIssuer != "" {
			args = append(args, "--certificate-oidc-issuer", v.OIDCIssuer)
		}
		if v.GitHubRepository != "" {
			args = append(args, "--certificate-github-workflow-repository", v.GitHubRepository)
		}
	}
	args = append(args, imageRef)
	out, err := exec.CommandContext(ctx, "cosign", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("catalog: cosign verify %q: %w\n%s", imageRef, err, out)
	}
	return nil
}

// ErrNoVerifier means that an image needs a signature check but no cosign key or identity is configured.
var ErrNoVerifier = errors.New("catalog: signature required but verification is not configured: set --cosign-key, or --cosign-identity and --cosign-oidc-issuer")

// UnconfiguredVerifier refuses every image. The gateway uses it when it has no cosign
// settings, so that a manifest with signature_required never runs unchecked (ADR-0006).
type UnconfiguredVerifier struct{}

func (UnconfiguredVerifier) Verify(context.Context, string) error { return ErrNoVerifier }

// MustVerify reports whether v has to accept the image before it runs. A gateway with
// cosign settings verifies every image, whatever the catalog says; the catalog can
// only add the requirement (ADR-0006).
func MustVerify(m Manifest, v Verifier) bool {
	_, unconfigured := v.(UnconfiguredVerifier)
	return m.SignatureRequired || !unconfigured
}

// NoopVerifier always succeeds. For tests only.
type NoopVerifier struct{}

func (NoopVerifier) Verify(_ context.Context, _ string) error { return nil }
