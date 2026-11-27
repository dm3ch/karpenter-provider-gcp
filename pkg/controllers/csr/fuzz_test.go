/*
Copyright 2026 The Karpenter GCP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csr

// Fuzz targets for code that reads bytes a requester controls. `go test` runs every
// seed as an ordinary unit test and `make fuzz` (the CI `Fuzz` job on pull requests) explores each
// target for a bounded time. Run one target for longer with, for example:
//
//	go test ./pkg/controllers/csr -run '^$' -fuzz '^FuzzParseKubeletClientRequest$' -fuzztime 1m
//
// Each target states a property: arbitrary input never panics, a rejected request
// yields no subject, and an accepted request satisfies what the approver relies on.
// Seeds hold a valid input and its empty, truncated and corrupted forms.
//
// Mutating raw bytes cannot re-sign a request, so almost every mutant of the raw
// target stops at the signature check. FuzzParseKubeletClientRequestFields therefore
// fuzzes the subject fields and signs the request itself, which reaches the subject
// policy behind the signature check.

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fuzzSigningKey is fixed so that seeds are identical on every run, which keeps a
// persisted corpus meaningful. Ed25519 signatures are deterministic.
var fuzzSigningKey = ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))

// signedRequest returns a validly signed PEM certificate request with the given
// subject and DNS names. It fails when the standard library cannot encode them,
// for example for strings that are not valid UTF-8.
func signedRequest(commonName string, organizations, dnsNames []string) ([]byte, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: commonName, Organization: organizations},
		DNSNames: dnsNames,
	}, fuzzSigningKey)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// requireParseInvariants checks that parseKubeletClientRequest does not panic on
// request, yields no subject or request for a rejected one, and for an accepted
// request returns a subject and parsed request that match the request as the
// standard library reads it.
func requireParseInvariants(t *testing.T, request []byte) {
	t.Helper()
	subject, parsed, err := parseKubeletClientRequest(request)
	if err != nil {
		require.Nil(t, parsed, "a rejected request must not yield a parsed request")
		require.Equal(t, kubeletClientSubject{}, subject, "a rejected request must not yield a subject")
		return
	}
	require.NotNil(t, parsed, "an accepted request must yield its parsed request")

	block, _ := pem.Decode(request)
	require.NotNil(t, block, "an accepted request must be PEM")
	require.Equal(t, "CERTIFICATE REQUEST", block.Type)
	req, err := x509.ParseCertificateRequest(block.Bytes)
	require.NoError(t, err, "an accepted request must parse")
	require.NoError(t, req.CheckSignature(), "an accepted request must be validly signed")
	require.Equal(t, req.Raw, parsed.Raw, "the parsed request must be the request that was sent")
	require.Empty(t, req.DNSNames, "an accepted request must not carry SANs")
	require.Empty(t, req.EmailAddresses)
	require.Empty(t, req.IPAddresses)
	require.Empty(t, req.URIs)

	require.NotEmpty(t, subject.nodeName)
	require.Equal(t, nodeUserPrefix+subject.nodeName, req.Subject.CommonName)
	require.Contains(t, req.Subject.Organization, nodesGroup)
	if subject.nodePoolOrg != "" {
		require.True(t, strings.HasPrefix(subject.nodePoolOrg, nodePoolOrgPrefix), "node pool organization %q", subject.nodePoolOrg)
	}
	if subject.instanceOrg != "" {
		require.True(t, strings.HasPrefix(subject.instanceOrg, instanceOrgPrefix), "instance organization %q", subject.instanceOrg)
	}
	var nodePoolOrgs, instanceOrgs int
	for _, o := range req.Subject.Organization {
		require.Truef(t, o == nodesGroup || o == subject.nodePoolOrg || o == subject.instanceOrg,
			"accepted request carries organization %q the subject does not account for", o)
		// Counted from the request, not the subject: a repeat that the subject collapses
		// into one field would still satisfy the check above.
		switch {
		case strings.HasPrefix(o, nodePoolOrgPrefix):
			nodePoolOrgs++
		case strings.HasPrefix(o, instanceOrgPrefix):
			instanceOrgs++
		}
	}
	require.LessOrEqual(t, nodePoolOrgs, 1, "an accepted request must carry at most one node pool organization")
	require.LessOrEqual(t, instanceOrgs, 1, "an accepted request must carry at most one instance organization")
}

// FuzzParseKubeletClientRequest checks the parser against arbitrary request bytes.
func FuzzParseKubeletClientRequest(f *testing.F) {
	valid, err := signedRequest(
		nodeUserPrefix+"node-1",
		[]string{nodesGroup, nodePoolOrgPrefix + "pool", instanceOrgPrefix + "123456789:us-central1-a:987654321"},
		nil,
	)
	require.NoError(f, err)
	der, _ := pem.Decode(valid)

	f.Add(valid)
	f.Add([]byte{})
	f.Add([]byte("not a csr"))
	f.Add(valid[:len(valid)/2])
	f.Add(append([]byte("junk\n"), valid...))
	f.Add(append(append([]byte{}, valid...), valid...))
	f.Add(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: []byte("not DER")}))
	f.Add(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der.Bytes}))
	f.Fuzz(func(t *testing.T, request []byte) {
		requireParseInvariants(t, request)
	})
}

// FuzzParseKubeletClientRequestFields signs a request over fuzzed subject fields so
// the subject policy behind the signature check is explored.
func FuzzParseKubeletClientRequestFields(f *testing.F) {
	const pool, instance = nodePoolOrgPrefix + "pool", instanceOrgPrefix + "123456789:us-central1-a:987654321"
	f.Add(nodeUserPrefix+"node-1", nodesGroup, pool, instance, "")
	f.Add(nodeUserPrefix+"node-1", nodesGroup, "", "", "")
	f.Add("", nodesGroup, pool, instance, "")
	f.Add("node-1", nodesGroup, pool, instance, "")
	f.Add(nodeUserPrefix, nodesGroup, "", "", "")
	f.Add(nodeUserPrefix+"node-1", pool, instance, "", "")
	f.Add(nodeUserPrefix+"node-1", nodesGroup, "system:masters", "", "")
	f.Add(nodeUserPrefix+"node-1", nodesGroup, pool, pool, "")
	f.Add(nodeUserPrefix+"node-1", nodesGroup, instance, instance, "")
	f.Add(nodeUserPrefix+"node-1", nodesGroup, pool, instance, "node-1.example.com")
	f.Fuzz(func(t *testing.T, commonName, org1, org2, org3, dnsName string) {
		var organizations, dnsNames []string
		for _, o := range []string{org1, org2, org3} {
			if o != "" {
				organizations = append(organizations, o)
			}
		}
		if dnsName != "" {
			dnsNames = []string{dnsName}
		}
		request, err := signedRequest(commonName, organizations, dnsNames)
		if err != nil {
			return // the standard library cannot encode it; hand-built encodings are the raw target's job
		}
		requireParseInvariants(t, request)
	})
}
