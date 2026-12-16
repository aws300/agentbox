package relay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/go-jose/go-jose/v4"

	"github.com/aws300/agentbox/backend/internal/core"
)

// keyedKMS is a KMS with several keys, addressed by key id.
type keyedKMS map[string]*fakeKMS

var errNoSuchKey = errors.New("NotFoundException")

func (k keyedKMS) GetPublicKey(
	ctx context.Context, in *kms.GetPublicKeyInput, opts ...func(*kms.Options),
) (*kms.GetPublicKeyOutput, error) {
	key, ok := k[*in.KeyId]
	if !ok {
		return nil, errNoSuchKey
	}

	return key.GetPublicKey(ctx, in, opts...)
}

func (k keyedKMS) Sign(ctx context.Context, in *kms.SignInput, opts ...func(*kms.Options)) (*kms.SignOutput, error) {
	key, ok := k[*in.KeyId]
	if !ok {
		return nil, errNoSuchKey
	}

	return key.Sign(ctx, in, opts...)
}

func newKeyedKMS(t *testing.T) keyedKMS {
	t.Helper()

	rsaKey := func() *fakeKMS {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}

		return &fakeKMS{rsa: key, usage: kmstypes.KeyUsageTypeSignVerify}
	}

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	a := rsaKey()

	return keyedKMS{
		"key-a":   a,
		"alias/a": a, // the same key under another name
		"key-b":   rsaKey(),
		"key-ec":  {ec: ecKey, usage: kmstypes.KeyUsageTypeSignVerify},
		"key-enc": {ec: ecKey, usage: kmstypes.KeyUsageTypeEncryptDecrypt},
	}
}

// published fetches the key set and the algorithms of the discovery document.
func published(t *testing.T, r *Relay) (jose.JSONWebKeySet, []string) {
	t.Helper()

	discoveryPath, jwksPath := r.Paths()
	h := r.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, jwksPath, nil))

	var set jose.JSONWebKeySet

	err := json.Unmarshal(rec.Body.Bytes(), &set)
	if err != nil {
		t.Fatalf("jwks: %v: %s", err, rec.Body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, discoveryPath, nil))

	var doc struct {
		Algs []string `json:"id_token_signing_alg_values_supported"`
	}

	err = json.Unmarshal(rec.Body.Bytes(), &doc)
	if err != nil {
		t.Fatal(err)
	}

	return set, doc.Algs
}

func kids(set jose.JSONWebKeySet) []string {
	out := make([]string, 0, len(set.Keys))
	for _, k := range set.Keys {
		out = append(out, k.KeyID)
	}

	return out
}

// The three configurations a rotation from key A to key B passes through.
// Every key keeps its kid in either role, and a token signed in one phase
// verifies against the key set of the neighbouring phases, which is what
// makes the rotation safe while replicas of two phases run side by side.
func TestRotationPublishesBothKeysAndSignsWithThePrimary(t *testing.T) {
	t.Parallel()

	fake := newKeyedKMS(t)
	now := time.Unix(1_800_000_000, 0)
	ctx := context.Background()

	phase := func(primary string, additional ...string) (*Relay, string) {
		t.Helper()

		signer, err := NewKMSSigner(ctx, fake, primary, AlgRS256, additional...)
		if err != nil {
			t.Fatal(err)
		}

		r, err := New(ctx, testConfig(), signer, WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatal(err)
		}

		token, _, err := r.Token(ctx, principal(now), core.Hop{Audience: testHopAud})
		if err != nil {
			t.Fatal(err)
		}

		return r, token
	}

	before, tokenBefore := phase("key-a")
	announce, tokenAnnounce := phase("key-a", "key-b")
	swapped, tokenSwapped := phase("key-b", "key-a")
	after, tokenAfter := phase("key-b")

	kidA, kidB := before.signer.KeyID(), after.signer.KeyID()
	if kidA == kidB {
		t.Fatal("two keys share a kid")
	}

	for name, tc := range map[string]struct {
		relay *Relay
		kids  []string
	}{
		"before":   {before, []string{kidA}},
		"announce": {announce, []string{kidA, kidB}},
		"swapped":  {swapped, []string{kidB, kidA}},
		"after":    {after, []string{kidB}},
	} {
		set, algs := published(t, tc.relay)
		if got := kids(set); !slices.Equal(got, tc.kids) {
			t.Errorf("%s: published kids %v, want %v (the signing key first)", name, got, tc.kids)
		}

		if !slices.Equal(algs, []string{AlgRS256}) {
			t.Errorf("%s: algorithms %v", name, algs)
		}

		for _, k := range set.Keys {
			if !k.IsPublic() || k.Use != "sig" || k.Algorithm != AlgRS256 {
				t.Errorf("%s: published key %+v", name, k)
			}
		}
	}

	// Tokens are signed with the primary only.
	for name, tc := range map[string]struct {
		relay *Relay
		token string
		kid   string
	}{
		"before": {before, tokenBefore, kidA}, "announce": {announce, tokenAnnounce, kidA},
		"swapped": {swapped, tokenSwapped, kidB}, "after": {after, tokenAfter, kidB},
	} {
		_, hdr := verify(t, tc.relay, tc.token)
		if hdr.KeyID != tc.kid {
			t.Errorf("%s: the token is signed with kid %q, want %q", name, hdr.KeyID, tc.kid)
		}
	}

	if n := len(fake["key-b"].signs); n != 2 {
		t.Errorf("key B signed %d tokens, want 2 (only as the primary)", n)
	}

	// A verifier that holds the key set of one phase accepts the tokens of
	// the next and of the previous one.
	verify(t, announce, tokenSwapped) // B is already published when it starts to sign
	verify(t, swapped, tokenAnnounce) // A is still published while its tokens live
	verify(t, announce, tokenBefore)
	verify(t, swapped, tokenAfter)
}

func TestAdditionalKeyOfAnotherType(t *testing.T) {
	t.Parallel()

	fake := newKeyedKMS(t)

	signer, err := NewKMSSigner(context.Background(), fake, "key-a", AlgRS256, "key-ec")
	if err != nil {
		t.Fatal(err)
	}

	r, err := New(context.Background(), testConfig(), signer)
	if err != nil {
		t.Fatal(err)
	}

	set, algs := published(t, r)
	if len(set.Keys) != 2 || set.Keys[0].Algorithm != AlgRS256 || set.Keys[1].Algorithm != AlgES256 {
		t.Fatalf("published keys: %+v", set.Keys)
	}

	if !slices.Equal(algs, []string{AlgRS256, AlgES256}) {
		t.Errorf("algorithms %v, want the signing key's first, then the next key's", algs)
	}
}

func TestAdditionalKeysAreCheckedAtStartup(t *testing.T) {
	t.Parallel()

	fake := newKeyedKMS(t)

	for name, additional := range map[string][]string{
		"the signing key under another name": {"alias/a"},
		"the same key twice":                 {"key-b", "key-b"},
		"a key that does not exist":          {"key-x"},
		"a key that cannot sign":             {"key-enc"},
	} {
		_, err := NewKMSSigner(context.Background(), fake, "key-a", AlgRS256, additional...)
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// A signer without additional keys, and one that is not a KMS signer,
	// publish exactly their own key.
	dev, err := NewDevSigner(AlgRS256)
	if err != nil {
		t.Fatal(err)
	}

	r, err := New(context.Background(), testConfig(), dev)
	if err != nil {
		t.Fatal(err)
	}

	if set, _ := published(t, r); len(set.Keys) != 1 {
		t.Errorf("a development signer publishes %d keys", len(set.Keys))
	}
}
