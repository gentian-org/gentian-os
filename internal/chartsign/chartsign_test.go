/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package chartsign

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
)

// The fixtures are a published chart's signature as the registry holds it
// (ghcr.io/gentian-org/charts/xwiki:1.6.8, signed by the gentian-apps CI) and
// the public-good trust root of the day it was recorded.
const signedRepository = "ghcr.io/gentian-org/charts/xwiki"

const signedDigest = "sha256:8a1b3c70a2e0c648daa999e2062bde3caf838817638141774b085b52fdde8048"

func fixture(t *testing.T) (*Sigstore, Signature) {
	t.Helper()
	raw, err := os.ReadFile("testdata/signatures.json")
	if err != nil {
		t.Fatal(err)
	}
	var sigs []Signature
	if err := json.Unmarshal(raw, &sigs); err != nil || len(sigs) != 1 {
		t.Fatalf("signatures: %v (%d)", err, len(sigs))
	}
	s := &Sigstore{Trust: func() (root.TrustedMaterial, error) {
		return root.NewTrustedRootFromPath("testdata/trusted_root.json")
	}}
	return s, sigs[0]
}

func TestAPublishedChartSignatureVerifies(t *testing.T) {
	s, sig := fixture(t)
	subject, err := s.Verify(sig, GentianOrg, signedRepository, signedDigest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(subject, "https://github.com/gentian-org/") {
		t.Errorf("subject %q is not a gentian-org workflow", subject)
	}
}

func TestASignatureIsRefused(t *testing.T) {
	cases := map[string]func(*Signer, *Signature, *string, *string){
		"for another digest": func(_ *Signer, _ *Signature, _, d *string) {
			*d = "sha256:" + strings.Repeat("0", 64)
		},
		"for another chart": func(_ *Signer, _ *Signature, r, _ *string) {
			*r = "ghcr.io/gentian-org/charts/other"
		},
		"by a workflow of another organization": func(s *Signer, _ *Signature, _, _ *string) {
			s.SubjectRegexp = `^https://github\.com/someone-else/`
		},
		"from another issuer": func(s *Signer, _ *Signature, _, _ *string) {
			s.Issuer = "https://accounts.example.invalid"
		},
		"over a changed payload": func(_ *Signer, sig *Signature, _, _ *string) {
			sig.Payload = []byte(strings.Replace(string(sig.Payload), "xwiki", "xwikj", 1))
		},
		"without the log's promise": func(_ *Signer, sig *Signature, _, _ *string) {
			sig.Bundle = nil
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			s, sig := fixture(t)
			signer, repository, digest := GentianOrg, signedRepository, signedDigest
			change(&signer, &sig, &repository, &digest)
			if _, err := s.Verify(sig, signer, repository, digest); err == nil {
				t.Fatal("verified")
			}
		})
	}
}

func TestAMissingTrustRootIsNotAFailedSignature(t *testing.T) {
	_, sig := fixture(t)
	s := &Sigstore{Trust: func() (root.TrustedMaterial, error) { return nil, errors.New("offline") }}
	_, err := s.Verify(sig, GentianOrg, signedRepository, signedDigest)
	var u Unreachable
	if !errors.As(err, &u) {
		t.Fatalf("err = %v, want Unreachable", err)
	}
}

type fakeRegistry struct {
	digest string
	sigs   []Signature
	err    error
	calls  int
}

func (f *fakeRegistry) Digest(context.Context, string, string) (string, error) {
	f.calls++
	return f.digest, f.err
}

func (f *fakeRegistry) Signatures(context.Context, string, string, string) ([]Signature, error) {
	return f.sigs, nil
}

func checker(reg *fakeRegistry, verify Verify, now *time.Time) *Checker {
	return &Checker{
		Signers: []Signer{GentianOrg}, Registry: reg, Verify: verify,
		Keep: time.Hour, Retry: time.Minute, Now: func() time.Time { return *now },
	}
}

func TestCheckerOutcomes(t *testing.T) {
	ok := func(Signature, Signer, string, string) (string, error) { return "workflow", nil }
	bad := func(Signature, Signer, string, string) (string, error) { return "", errors.New("bad") }
	mirrored := Chart{Repository: "oci://ghcr.io/gentian-org/charts", Name: "xwiki", Version: "1.6.8"}
	cases := []struct {
		name   string
		chart  Chart
		reg    *fakeRegistry
		verify Verify
		want   Outcome
	}{
		{"a repository without a signer", Chart{Repository: "oci://registry.example.invalid/charts", Name: "x", Version: "1"}, &fakeRegistry{}, ok, NoSigner},
		{"a repository that only begins like a signed one", Chart{Repository: "oci://ghcr.io/gentian-org/charts-other", Name: "x", Version: "1"}, &fakeRegistry{}, ok, NoSigner},
		{"a repository below a signed one", Chart{Repository: "oci://ghcr.io/gentian-org/charts/more", Name: "x", Version: "1"}, &fakeRegistry{digest: signedDigest, sigs: []Signature{{}}}, ok, Verified},
		{"a signed chart", mirrored, &fakeRegistry{digest: signedDigest, sigs: []Signature{{}}}, ok, Verified},
		{"an unsigned chart", mirrored, &fakeRegistry{digest: signedDigest}, ok, Unsigned},
		{"a badly signed chart", mirrored, &fakeRegistry{digest: signedDigest, sigs: []Signature{{}, {}}}, bad, Invalid},
		{"an unreachable registry", mirrored, &fakeRegistry{err: errors.New("down")}, ok, Unchecked},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			now := time.Now()
			got := checker(c.reg, c.verify, &now).Check(context.Background(), c.chart)
			if got.Outcome != c.want {
				t.Fatalf("outcome %s, want %s: %s", got.Outcome, c.want, got.Message)
			}
		})
	}
}

func TestCheckerRemembersForAWhile(t *testing.T) {
	ok := func(Signature, Signer, string, string) (string, error) { return "workflow", nil }
	chart := Chart{Repository: "oci://ghcr.io/gentian-org/charts", Name: "xwiki", Version: "1.6.8"}
	now := time.Now()

	reg := &fakeRegistry{digest: signedDigest, sigs: []Signature{{}}}
	c := checker(reg, ok, &now)
	c.Check(context.Background(), chart)
	c.Check(context.Background(), chart)
	if reg.calls != 1 {
		t.Errorf("a finding was not reused: %d registry calls", reg.calls)
	}
	now = now.Add(2 * time.Hour)
	c.Check(context.Background(), chart)
	if reg.calls != 2 {
		t.Errorf("an old finding was reused: %d registry calls", reg.calls)
	}

	// A check that could not be made is tried again sooner.
	down := &fakeRegistry{err: errors.New("down")}
	c = checker(down, ok, &now)
	c.Check(context.Background(), chart)
	now = now.Add(2 * time.Minute)
	c.Check(context.Background(), chart)
	if down.calls != 2 {
		t.Errorf("an unchecked finding was kept: %d registry calls", down.calls)
	}
}
