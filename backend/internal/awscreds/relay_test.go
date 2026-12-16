package awscreds

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/relay"
)

var _ TokenSource = (*relay.Relay)(nil)

// TestWithRelay runs the web identity path against the real relay: the token
// handed to STS is addressed to STS and carries the tags and the source
// identity AWS reads.
func TestWithRelay(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Server: config.Server{PublicURL: "https://agentbox.example.com"},
		Relay:  config.Relay{DevKey: true, Algorithm: relay.AlgES256},
		AWS:    config.AWS{Region: "us-west-2", DataPlaneRoleARN: dataRole, MaintenanceRoleARN: maintRole},
	}

	signer, err := relay.SignerFromConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	rl, err := relay.New(context.Background(), cfg, signer)
	if err != nil {
		t.Fatal(err)
	}

	f := newFixture(t, "")

	s, err := New(context.Background(), cfg, rl, f.audit, WithSTS(f.sts))
	if err != nil {
		t.Fatal(err)
	}

	p := coretest.Principal("alice")

	_, err = s.Config(coretest.Ctx(p), p)
	if err != nil {
		t.Fatal(err)
	}

	_, err = s.Maintenance(context.Background(), p.OwnerKey)
	if err != nil {
		t.Fatal(err)
	}

	claims := func(token string) map[string]any {
		t.Helper()

		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			t.Fatalf("not a JWT: %d parts", len(parts))
		}

		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			t.Fatal(err)
		}

		var c map[string]any

		err = json.Unmarshal(raw, &c)
		if err != nil {
			t.Fatal(err)
		}

		return c
	}

	c := claims(*f.sts.web[0].WebIdentityToken)
	tags, _ := json.Marshal(c[relay.ClaimAWSTags])

	if c["aud"] != relay.STSAudience || c[relay.ClaimAWSSourceIdentity] != s.SourceIdentity(p) ||
		string(tags) != `{"principal_tags":{"Project":["p1"]}}` {
		t.Errorf("claims: %v", c)
	}

	bg := claims(*f.sts.web[1].WebIdentityToken)
	if bg["sub"] != relay.BackgroundSubject || bg[relay.ClaimAWSSourceIdentity] != backgroundSourceIdentity(p.OwnerKey) {
		t.Errorf("background claims: %v", bg)
	}

	if _, ok := bg[relay.ClaimAWSTags]; ok {
		t.Error("a background token carries session tags")
	}
}
