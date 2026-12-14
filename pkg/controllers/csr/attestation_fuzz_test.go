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

// Fuzz targets for the attestation code, which reads bytes a requester controls: the
// attestation envelope, the TPM structures inside it and the Compute-returned key.
// `go test` runs every seed as an ordinary unit test and `make fuzz` explores each
// target for a bounded time. Run one target for longer with, for example:
//
//	go test ./pkg/controllers/csr -run '^$' -fuzz '^FuzzVerifyAttestationProof$' -fuzztime 1m
//
// Each target states a property: arbitrary input never panics, and invalid input is
// never accepted. Seeds hold a valid input and its empty, truncated and corrupted
// forms.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-tpm/tpm2"
	"github.com/stretchr/testify/require"
)

// newFuzzAttestationFixture returns a fixture that is identical in every process.
// `go test -fuzz` runs the target setup in each worker, and the coordinator hands
// its seeds and cached corpus to the workers. A random CSR would fail the embedded
// CSR check, and a random attestation key would fail the signature check, for every
// seed in all but the process that produced it. The CSR key is fixed, and
// ecdsa.PrivateKey.Sign is deterministic when the CSR is created with a nil rand.
// The RSA attestation key is derived from fixed primes (see fuzzAttestationKey) and
// PKCS#1 v1.5 signatures are deterministic.
func newFuzzAttestationFixture(f *testing.F) *attestationFixture {
	f.Helper()
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), bytes.Repeat([]byte{1}, 32))
	require.NoError(f, err)
	der, err := x509.CreateCertificateRequest(nil, &x509.CertificateRequest{}, key)
	require.NoError(f, err)
	ak := fuzzAttestationKey()
	data, sig := certifyKey(f, key, ak)
	return &attestationFixture{vm: attestationVM, key: key, ak: ak, der: der, data: data, sig: sig}
}

// fuzzAttestationKey returns the same 2048-bit RSA test key in every process.
// rsa.GenerateKey ignores a deterministic reader, and a PEM-encoded private key
// would look like a leaked credential, so the primes are the first primes found
// by searching upwards from SHA-256 derived starting points.
var fuzzAttestationKey = sync.OnceValue(func() *rsa.PrivateKey {
	const e = 65537
	one := big.NewInt(1)
	nextPrime := func(label string) *big.Int {
		var seed []byte
		for counter := byte(0); len(seed) < 128; counter++ {
			block := sha256.Sum256([]byte{counter, label[0]})
			seed = append(seed, block[:]...)
		}
		p := new(big.Int).SetBytes(seed[:128])                  // 1024 bits
		p.SetBit(p, 1023, 1).SetBit(p, 1022, 1).SetBit(p, 0, 1) // so that the product has 2048 bits
		for ; ; p.Add(p, big.NewInt(2)) {
			// e must be invertible modulo p-1.
			pMinusOne := new(big.Int).Sub(p, one)
			if p.ProbablyPrime(20) && new(big.Int).Mod(pMinusOne, big.NewInt(e)).Sign() != 0 {
				return p
			}
		}
	}
	p, q := nextPrime("p"), nextPrime("q")
	phi := new(big.Int).Mul(new(big.Int).Sub(p, one), new(big.Int).Sub(q, one))
	key := &rsa.PrivateKey{
		PublicKey: rsa.PublicKey{N: new(big.Int).Mul(p, q), E: e},
		D:         new(big.Int).ModInverse(big.NewInt(e), phi),
		Primes:    []*big.Int{p, q},
	}
	if err := key.Validate(); err != nil {
		panic(err)
	}
	key.Precompute()
	return key
})

// FuzzVerifyAttestationProof checks that no evidence other than the genuine pair
// verifies and that arbitrary evidence never panics.
func FuzzVerifyAttestationProof(f *testing.F) {
	fixture := newFuzzAttestationFixture(f)
	csr := fixture.csrRequest(f)
	f.Add(fixture.data, fixture.sig)
	f.Add(fixture.data, fixture.sig[:len(fixture.sig)-1])
	f.Add(fixture.data[:len(fixture.data)-1], fixture.sig)
	f.Add([]byte{}, []byte{})
	f.Add(fixture.sig, fixture.data)
	f.Fuzz(func(t *testing.T, data, sig []byte) {
		err := verifyAttestationProof(fixture.proof(data, sig), csr, &fixture.ak.PublicKey)
		if string(data) == string(fixture.data) && string(sig) == string(fixture.sig) {
			require.NoError(t, err)
			return
		}
		require.Error(t, err)
	})
}

// FuzzVerifyAttestationProofSigned checks that fuzzed TPM data, signed by the
// attestation key, is only accepted when it is a canonical TPM_GENERATED certify
// structure whose Name is the CSR key's. Mutated bytes cannot be re-signed in
// FuzzVerifyAttestationProof, so there they stop at the signature check; here the
// target signs the input itself and reaches the TPM structure checks.
func FuzzVerifyAttestationProofSigned(f *testing.F) {
	fixture := newFuzzAttestationFixture(f)
	csr := fixture.csrRequest(f)
	wantName, ok := certifiedName(fixture.data)
	require.True(f, ok)
	f.Add(fixture.data)
	f.Add(fixture.data[:len(fixture.data)-1])
	f.Add(append(append([]byte{}, fixture.data...), 0))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		proof := fixture.proof(data, signAttestation(t, fixture.ak, data))
		if err := verifyAttestationProof(proof, csr, &fixture.ak.PublicKey); err != nil {
			return
		}
		// Independently of tpm2.Unmarshal: check the magic, the certify type, the
		// Name and that nothing trails the structure.
		require.GreaterOrEqual(t, len(data), 6)
		require.Equal(t, uint32(tpm2.TPMGeneratedValue), binary.BigEndian.Uint32(data))
		require.Equal(t, uint16(tpm2.TPMSTAttestCertify), binary.BigEndian.Uint16(data[4:]))
		name, ok := certifiedName(data)
		require.True(t, ok, "accepted data must be a complete certify structure without trailing bytes")
		require.Equal(t, wantName, name)
	})
}

// certifiedName reads the certified object's Name out of a TPMS_ATTEST certify
// structure by hand, following the TPM 2.0 layout. It reports false when the
// structure is truncated or has trailing bytes.
func certifiedName(data []byte) ([]byte, bool) {
	offset := 6 // magic and type
	sized := func() ([]byte, bool) {
		if len(data) < offset+2 {
			return nil, false
		}
		size := int(binary.BigEndian.Uint16(data[offset:]))
		offset += 2
		if len(data) < offset+size {
			return nil, false
		}
		value := data[offset : offset+size]
		offset += size
		return value, true
	}
	// Qualified signer and extra data.
	for range 2 {
		if _, ok := sized(); !ok {
			return nil, false
		}
	}
	offset += 17 + 8 // clock info and firmware version
	name, ok := sized()
	if !ok {
		return nil, false
	}
	if _, ok := sized(); !ok { // qualified name
		return nil, false
	}
	return name, offset == len(data)
}

// FuzzParseAttestationEnvelope checks that arbitrary requests never panic and
// that an accepted envelope yields complete evidence and no partial result on error.
func FuzzParseAttestationEnvelope(f *testing.F) {
	fixture := newFuzzAttestationFixture(f)
	csr := fixture.csrRequest(f)
	valid := encodePEMBlocks(fixture.blocks(f))
	f.Add(valid)
	f.Add([]byte{})
	f.Add([]byte("-----BEGIN CERTIFICATE REQUEST-----\n"))
	f.Add(append([]byte("junk\n"), valid...))
	f.Add(valid[:len(valid)/2])
	f.Add(append(append([]byte{}, valid...), valid...))
	f.Fuzz(func(t *testing.T, request []byte) {
		proof, err := parseAttestationEnvelope(request, csr)
		if err != nil {
			require.Equal(t, attestationProof{}, proof)
			return
		}
		require.NotEmpty(t, proof.attestationData)
		require.NotEmpty(t, proof.attestationSignature)
		require.NotZero(t, proof.vm.ID)
		require.NotZero(t, proof.vm.ProjectNumber)
		require.NotEmpty(t, proof.vm.Name)
		require.NotEmpty(t, proof.vm.Zone)
		require.NotEmpty(t, proof.vm.ProjectID)
	})
}

// FuzzParseAttestationKey checks that an arbitrary Compute-returned key string
// never panics and only an RSA public key is accepted.
func FuzzParseAttestationKey(f *testing.F) {
	fixture := newAttestationFixture(f)
	valid := fixture.attestationKeyPEM(f)
	f.Add(valid)
	f.Add("")
	f.Add("-----BEGIN PUBLIC KEY-----\n")
	f.Add(strings.ReplaceAll(valid, "PUBLIC KEY", "PRIVATE KEY"))
	f.Add(valid[:len(valid)/2])
	f.Add(string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("not DER")})))
	f.Fuzz(func(t *testing.T, pemEncoded string) {
		key, err := parseAttestationKey(pemEncoded)
		if err != nil {
			require.Nil(t, key)
			return
		}
		require.NotNil(t, key)
		require.NotNil(t, key.N)
		require.Positive(t, key.E)
	})
}

// FuzzGKEKubeletPublic checks that every valid public point of an accepted curve
// converts to a TPM object whose Name is a SHA-256 Name, and that coordinates are
// minimally encoded as GKE's template requires.
func FuzzGKEKubeletPublic(f *testing.F) {
	curves := []elliptic.Curve{elliptic.P224(), elliptic.P256(), elliptic.P384(), elliptic.P521()}
	for i, curve := range curves {
		key, err := ecdsa.GenerateKey(curve, rand.Reader)
		require.NoError(f, err)
		point, err := key.PublicKey.Bytes()
		require.NoError(f, err)
		f.Add(uint8(i), point)
	}
	f.Add(uint8(0), []byte{})
	f.Add(uint8(1), []byte{4})
	f.Fuzz(func(t *testing.T, curve uint8, point []byte) {
		key, err := ecdsa.ParseUncompressedPublicKey(curves[int(curve)%len(curves)], point)
		if err != nil {
			return // only an on-curve point can come from a parsed CSR
		}
		public, err := gkeKubeletPublic(key)
		require.NoError(t, err)
		name, err := tpm2.ObjectName(public)
		require.NoError(t, err)
		require.Len(t, name.Buffer, 2+32)
		coordinates, err := public.Unique.ECC()
		require.NoError(t, err)
		for _, coordinate := range [][]byte{coordinates.X.Buffer, coordinates.Y.Buffer} {
			require.False(t, len(coordinate) > 0 && coordinate[0] == 0, "coordinates must be minimally encoded")
		}
	})
}
