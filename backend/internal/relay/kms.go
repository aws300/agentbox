package relay

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/go-jose/go-jose/v4"

	"github.com/aws300/agentbox/backend/internal/config"
)

// KMSClient is the part of the KMS API the relay uses. *kms.Client implements
// it; tests use a fake.
type KMSClient interface {
	GetPublicKey(ctx context.Context, in *kms.GetPublicKeyInput, opts ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error)
	Sign(ctx context.Context, in *kms.SignInput, opts ...func(*kms.Options)) (*kms.SignOutput, error)
}

// KMSSigner signs with an asymmetric KMS key. The private key never leaves
// KMS; the pod role needs kms:Sign and kms:GetPublicKey on that key and
// nothing else.
type KMSSigner struct {
	client KMSClient
	keyID  string
	alg    string
	spec   kmstypes.SigningAlgorithmSpec
	jwk    jose.JSONWebKey
	// additional are the public keys of relay.additional_kms_key_ids.
	additional []jose.JSONWebKey
}

// kmsKey is the public half of an asymmetric KMS signing key.
type kmsKey struct {
	alg  string
	spec kmstypes.SigningAlgorithmSpec
	jwk  jose.JSONWebKey
}

// readKMSKey reads the public key of keyID and checks that the key can sign
// with alg. alg "" selects RS256 for an RSA key and ES256 for a P-256 key.
func readKMSKey(ctx context.Context, client KMSClient, keyID, alg string) (*kmsKey, error) {
	out, err := client.GetPublicKey(ctx, &kms.GetPublicKeyInput{KeyId: aws.String(keyID)})
	if err != nil {
		return nil, fmt.Errorf("relay: kms:GetPublicKey: %w", err)
	}

	if out.KeyUsage != kmstypes.KeyUsageTypeSignVerify {
		return nil, fmt.Errorf("relay: the KMS key usage is %q, not SIGN_VERIFY", out.KeyUsage)
	}

	// GetPublicKey returns a DER SubjectPublicKeyInfo.
	pub, err := x509.ParsePKIXPublicKey(out.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("relay: parse the KMS public key: %w", err)
	}

	alg = algorithmFor(pub, alg)

	var spec kmstypes.SigningAlgorithmSpec

	switch alg {
	case AlgRS256:
		spec = kmstypes.SigningAlgorithmSpecRsassaPkcs1V15Sha256
	case AlgES256:
		spec = kmstypes.SigningAlgorithmSpecEcdsaSha256
	default:
		return nil, fmt.Errorf("relay: unsupported algorithm %q", alg)
	}

	if !slices.Contains(out.SigningAlgorithms, spec) {
		return nil, fmt.Errorf("relay: the KMS key (%s) does not support %s", out.KeySpec, spec)
	}

	jwk, err := publicJWK(pub, alg)
	if err != nil {
		return nil, err
	}

	return &kmsKey{alg: alg, spec: spec, jwk: jwk}, nil
}

// NewKMSSigner reads the public key of keyID and checks that the key can sign
// with alg. alg "" selects RS256 for an RSA key and ES256 for a P-256 key.
//
// additionalKeyIDs are keys that are published but never signed with
// (relay.additional_kms_key_ids): the next signing key before a rotation, the
// previous one after it. Only kms:GetPublicKey is called on them. Each uses
// the algorithm its key type implies, so a rotation may change the key type.
// A key that is the signing key or another additional key under a different
// name (an alias and an ARN, say) is refused: the list would then not publish
// what its author believes it does.
func NewKMSSigner(
	ctx context.Context, client KMSClient, keyID, alg string, additionalKeyIDs ...string,
) (*KMSSigner, error) {
	if keyID == "" {
		return nil, errors.New("relay: a KMS key id is required")
	}

	key, err := readKMSKey(ctx, client, keyID, alg)
	if err != nil {
		return nil, err
	}

	s := &KMSSigner{client: client, keyID: keyID, alg: key.alg, spec: key.spec, jwk: key.jwk}
	kids := map[string]bool{key.jwk.KeyID: true}

	for i, id := range additionalKeyIDs {
		more, err := readKMSKey(ctx, client, id, "")
		if err != nil {
			return nil, fmt.Errorf("additional key %d: %w", i, err)
		}

		if kids[more.jwk.KeyID] {
			return nil, fmt.Errorf("relay: additional key %d is the signing key or an additional key listed before it", i)
		}

		kids[more.jwk.KeyID] = true
		s.additional = append(s.additional, more.jwk)
	}

	return s, nil
}

// Algorithm implements Signer.
func (s *KMSSigner) Algorithm() string { return s.alg }

// KeyID implements Signer.
func (s *KMSSigner) KeyID() string { return s.jwk.KeyID }

// PublicJWK implements Signer.
func (s *KMSSigner) PublicJWK() jose.JSONWebKey { return s.jwk }

// AdditionalJWKs implements KeyPublisher: the public keys that are published
// but not signed with.
func (s *KMSSigner) AdditionalJWKs() []jose.JSONWebKey { return slices.Clone(s.additional) }

// Sign implements Signer. The signing input is hashed here and sent as a
// digest: a token with many claims can exceed the 4096 bytes KMS accepts as a
// raw message.
func (s *KMSSigner) Sign(ctx context.Context, signingInput []byte) ([]byte, error) {
	digest := sha256.Sum256(signingInput)

	out, err := s.client.Sign(ctx, &kms.SignInput{
		KeyId:            aws.String(s.keyID),
		Message:          digest[:],
		MessageType:      kmstypes.MessageTypeDigest,
		SigningAlgorithm: s.spec,
	})
	if err != nil {
		return nil, fmt.Errorf("relay: kms:Sign: %w", err)
	}

	if s.alg == AlgES256 {
		// KMS returns ECDSA signatures DER-encoded; JWS wants R||S.
		return ecdsaDERToRaw(out.Signature, p256Size)
	}

	return out.Signature, nil
}

// SignerFromConfig builds the signer the configuration asks for: the
// development signer when relay.dev_key is true, otherwise the KMS key
// relay.kms_key_id (publishing relay.additional_kms_key_ids as well), reached with the process's own AWS credentials (IRSA or
// the default chain). Signing relay tokens is the only thing those
// credentials are used for.
func SignerFromConfig(ctx context.Context, cfg *config.Config) (Signer, error) {
	if cfg.Relay.DevKey {
		if cfg.Relay.KMSKeyID != "" {
			return nil, errors.New("relay: dev_key and kms_key_id are mutually exclusive")
		}

		return NewDevSigner(cfg.Relay.Algorithm)
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.AWS.Region))
	if err != nil {
		return nil, fmt.Errorf("relay: load AWS configuration: %w", err)
	}

	return NewKMSSigner(ctx, kms.NewFromConfig(awsCfg), cfg.Relay.KMSKeyID, cfg.Relay.Algorithm,
		cfg.Relay.AdditionalKMSKeyIDs...)
}
