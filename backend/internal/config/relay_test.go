package config_test

import (
	"bytes"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/aws300/agentbox/backend/internal/config"
)

func TestRelayAdditionalKeys(t *testing.T) {
	t.Parallel()

	const (
		a = "arn:aws:kms:us-west-2:111122223333:key/aaaa"
		b = "arn:aws:kms:us-west-2:111122223333:key/bbbb"
		c = "arn:aws:kms:us-west-2:111122223333:key/cccc"
	)

	tests := []struct {
		name  string
		relay config.Relay
		want  string // "" means valid
	}{
		{"none", config.Relay{KMSKeyID: a}, ""},
		{"next key published", config.Relay{KMSKeyID: a, AdditionalKMSKeyIDs: []string{b}}, ""},
		{"two", config.Relay{KMSKeyID: a, AdditionalKMSKeyIDs: []string{b, c}}, ""},
		{"the signing key", config.Relay{KMSKeyID: a, AdditionalKMSKeyIDs: []string{b, a}}, "additional_kms_key_ids[1]: is kms_key_id"},
		{"duplicate", config.Relay{KMSKeyID: a, AdditionalKMSKeyIDs: []string{b, c, b}}, "additional_kms_key_ids[2]: listed twice"},
		{"empty entry", config.Relay{KMSKeyID: a, AdditionalKMSKeyIDs: []string{""}}, "additional_kms_key_ids[0]: empty"},
		{"with a dev key", config.Relay{DevKey: true, AdditionalKMSKeyIDs: []string{b}}, "needs kms_key_id"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// The other sections of an empty configuration have errors of
			// their own; only the relay's are looked at.
			err := (&config.Config{Relay: tc.relay}).Validate()

			switch {
			case tc.want == "" && err != nil && strings.Contains(err.Error(), "additional_kms_key_ids"):
				t.Fatalf("valid configuration refused: %v", err)
			case tc.want == "":
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestRelayAdditionalKeysAreParsed(t *testing.T) {
	t.Parallel()

	var cfg config.Config

	// Strict, as config.Parse decodes: an unknown key is an error.
	dec := yaml.NewDecoder(bytes.NewReader([]byte("relay:\n  kms_key_id: a\n  additional_kms_key_ids: [b, c]\n")))
	dec.KnownFields(true)

	err := dec.Decode(&cfg)
	if err != nil {
		t.Fatal(err)
	}

	if got := cfg.Relay.AdditionalKMSKeyIDs; len(got) != 2 || got[0] != "b" || got[1] != "c" {
		t.Fatalf("additional_kms_key_ids = %v", got)
	}
}
