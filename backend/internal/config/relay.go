package config

import (
	"errors"
	"fmt"
)

// Relay is the signer of hop tokens (docs/architecture.zh.md §5.7).
type Relay struct {
	// Issuer is the iss of relay tokens and the base of the discovery
	// document and JWKS. Default: <server.public_url>/relay.
	Issuer string `yaml:"issuer"`
	// KMSKeyID is the id or ARN of the asymmetric KMS signing key. The
	// private key never leaves KMS.
	KMSKeyID string `yaml:"kms_key_id"`
	// AdditionalKMSKeyIDs are further asymmetric KMS keys whose public halves
	// are published in the key set next to the signing key's. Nothing is
	// ever signed with them. They make a rotation of kms_key_id possible
	// without an outage: the next key is listed here before it becomes the
	// signing key, and the previous one stays here until the last token it
	// signed has expired (the procedure is in the doc of internal/relay).
	AdditionalKMSKeyIDs []string `yaml:"additional_kms_key_ids"`
	// Algorithm is the JWS algorithm matching the key spec: RS256 or ES256.
	Algorithm string `yaml:"algorithm"`
	// DevKey true signs with a key generated in process memory at startup.
	// For local runs and tests only; refused when KMSKeyID is set, and
	// AWS cannot verify its tokens across restarts.
	DevKey bool `yaml:"dev_key"`
	// MaxTTL caps the lifetime of a relay token. Default and maximum 5m.
	MaxTTL Duration `yaml:"max_ttl"`
}

func (r *Relay) validate() error {
	var errs []error

	if (r.KMSKeyID == "") == !r.DevKey {
		errs = append(errs, errors.New("relay: exactly one of kms_key_id and dev_key is required"))
	}

	seen := map[string]bool{}

	for i, id := range r.AdditionalKMSKeyIDs {
		switch {
		case id == "":
			errs = append(errs, fmt.Errorf("relay.additional_kms_key_ids[%d]: empty", i))
		case id == r.KMSKeyID:
			errs = append(errs, fmt.Errorf(
				"relay.additional_kms_key_ids[%d]: is kms_key_id; the signing key is always published", i))
		case seen[id]:
			errs = append(errs, fmt.Errorf("relay.additional_kms_key_ids[%d]: listed twice", i))
		}

		seen[id] = true
	}

	if len(r.AdditionalKMSKeyIDs) > 0 && r.KMSKeyID == "" {
		errs = append(errs, errors.New("relay.additional_kms_key_ids: needs kms_key_id; a dev_key is never rotated"))
	}

	if r.Issuer != "" {
		// AWS fetches the discovery document and the keys from this address.
		_, err := httpsURL("relay.issuer", r.Issuer)
		if err != nil {
			errs = append(errs, err)
		}
	}

	if r.Algorithm != "" && r.Algorithm != "RS256" && r.Algorithm != "ES256" {
		errs = append(errs, fmt.Errorf("relay.algorithm %q: RS256 or ES256", r.Algorithm))
	}

	if r.MaxTTL.D() < 0 || r.MaxTTL.D() > relayMaxTTL {
		errs = append(errs, fmt.Errorf("relay.max_ttl: positive and at most %s", relayMaxTTL))
	}

	return errors.Join(errs...)
}
