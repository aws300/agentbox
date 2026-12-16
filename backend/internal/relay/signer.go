package relay

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"

	"github.com/go-jose/go-jose/v4"
)

// The JWS algorithms a relay key may use. Both are accepted by STS for
// AssumeRoleWithWebIdentity.
const (
	AlgRS256 = "RS256"
	AlgES256 = "ES256"
)

// p256Size is the byte length of one P-256 coordinate, and of each half of a
// JWS ES256 signature (RFC 7518 §3.4).
const p256Size = 32

// devRSABits is the size of the in-memory development key.
const devRSABits = 2048

// Signer signs relay tokens with one asymmetric key and publishes its public
// half. The private key is never available to the relay itself.
type Signer interface {
	// Algorithm is the JWS algorithm: RS256 or ES256.
	Algorithm() string
	// KeyID is the kid of the token header and of the published key.
	KeyID() string
	// PublicJWK is the public key as published in the JWKS.
	PublicJWK() jose.JSONWebKey
	// Sign returns the JWS signature of signingInput (the ASCII
	// "header.payload"), in the JWS encoding of the algorithm: PKCS #1 v1.5
	// for RS256, the fixed-length R||S for ES256.
	Sign(ctx context.Context, signingInput []byte) ([]byte, error)
}

// KeyPublisher is implemented by a Signer that publishes more verification
// keys than the one it signs with: the next and the previous signing key
// during a rotation. The relay never signs with them.
type KeyPublisher interface {
	// AdditionalJWKs are the further public keys of the JWKS. Their kids
	// differ from each other and from KeyID.
	AdditionalJWKs() []jose.JSONWebKey
}

// publicJWK builds the published key and its kid. The kid is the RFC 7638
// thumbprint of the key, so it changes exactly when the key does and reveals
// nothing about where the key is kept.
func publicJWK(pub crypto.PublicKey, alg string) (jose.JSONWebKey, error) {
	switch k := pub.(type) {
	case *rsa.PublicKey:
		if alg != AlgRS256 {
			return jose.JSONWebKey{}, fmt.Errorf("relay: an RSA key cannot sign %s", alg)
		}
	case *ecdsa.PublicKey:
		if alg != AlgES256 || k.Curve != elliptic.P256() {
			return jose.JSONWebKey{}, fmt.Errorf("relay: an EC key signs ES256 only, and must be P-256 (got %s)", alg)
		}
	default:
		return jose.JSONWebKey{}, fmt.Errorf("relay: unsupported public key type %T", pub)
	}

	jwk := jose.JSONWebKey{Key: pub, Algorithm: alg, Use: "sig"}

	sum, err := jwk.Thumbprint(crypto.SHA256)
	if err != nil {
		return jose.JSONWebKey{}, fmt.Errorf("relay: key thumbprint: %w", err)
	}

	jwk.KeyID = base64.RawURLEncoding.EncodeToString(sum)

	return jwk, nil
}

// algorithmFor returns the algorithm to use with pub: the configured one, or
// the one the key type implies when none is configured.
func algorithmFor(pub crypto.PublicKey, configured string) string {
	if configured != "" {
		return configured
	}

	if _, ok := pub.(*ecdsa.PublicKey); ok {
		return AlgES256
	}

	return AlgRS256
}

// ecdsaDERToRaw converts an ASN.1 DER ECDSA signature (SEQUENCE of two
// INTEGERs, the format KMS and X9.62 use) to the JWS form: R and S as
// fixed-length big-endian values, concatenated.
func ecdsaDERToRaw(der []byte, size int) ([]byte, error) {
	var sig struct{ R, S *big.Int }

	rest, err := asn1.Unmarshal(der, &sig)
	if err != nil {
		return nil, fmt.Errorf("relay: ECDSA signature is not DER: %w", err)
	}

	if len(rest) != 0 {
		return nil, errors.New("relay: trailing data after the ECDSA signature")
	}

	if sig.R == nil || sig.S == nil || sig.R.Sign() <= 0 || sig.S.Sign() <= 0 ||
		sig.R.BitLen() > size*8 || sig.S.BitLen() > size*8 {
		return nil, errors.New("relay: ECDSA signature values out of range")
	}

	raw := make([]byte, 2*size)
	sig.R.FillBytes(raw[:size])
	sig.S.FillBytes(raw[size:])

	return raw, nil
}

// DevSigner signs with a key generated in process memory. It exists for local
// runs and tests (relay.dev_key): the key is lost at exit, differs between
// replicas, and is not protected by KMS.
type DevSigner struct {
	alg string
	jwk jose.JSONWebKey
	key crypto.Signer
}

// NewDevSigner generates a key for alg ("" means RS256).
func NewDevSigner(alg string) (*DevSigner, error) {
	var (
		key crypto.Signer
		err error
	)

	switch alg {
	case "", AlgRS256:
		alg = AlgRS256
		key, err = rsa.GenerateKey(rand.Reader, devRSABits)
	case AlgES256:
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	default:
		return nil, fmt.Errorf("relay: unsupported algorithm %q", alg)
	}

	if err != nil {
		return nil, fmt.Errorf("relay: generate development key: %w", err)
	}

	jwk, err := publicJWK(key.Public(), alg)
	if err != nil {
		return nil, err
	}

	return &DevSigner{alg: alg, jwk: jwk, key: key}, nil
}

// Algorithm implements Signer.
func (s *DevSigner) Algorithm() string { return s.alg }

// KeyID implements Signer.
func (s *DevSigner) KeyID() string { return s.jwk.KeyID }

// PublicJWK implements Signer.
func (s *DevSigner) PublicJWK() jose.JSONWebKey { return s.jwk }

// Sign implements Signer.
func (s *DevSigner) Sign(_ context.Context, signingInput []byte) ([]byte, error) {
	digest := sha256.Sum256(signingInput)

	sig, err := s.key.Sign(rand.Reader, digest[:], crypto.SHA256)
	if err != nil {
		return nil, fmt.Errorf("relay: sign: %w", err)
	}

	if s.alg == AlgES256 {
		// crypto.Signer returns DER for ECDSA, like KMS.
		return ecdsaDERToRaw(sig, p256Size)
	}

	return sig, nil
}
