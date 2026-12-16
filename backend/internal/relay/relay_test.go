package relay

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/go-jose/go-jose/v4"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

const (
	testPublicURL = "https://agentbox.example.com"
	testIssuerAud = "https://api.example.com"
	testHopAud    = "https://gateway.example.com/mcp"
)

func testConfig() *config.Config {
	return &config.Config{
		Server:  config.Server{PublicURL: testPublicURL},
		Issuers: []config.Issuer{{Name: "a", Issuer: "https://auth.example.com", Audience: testIssuerAud}},
		Relay:   config.Relay{DevKey: true},
		AWS:     config.AWS{Region: "us-west-2"},
	}
}

func newRelay(t *testing.T, alg string, now time.Time, opts ...Option) *Relay {
	t.Helper()

	signer, err := NewDevSigner(alg)
	if err != nil {
		t.Fatal(err)
	}

	opts = append([]Option{WithClock(func() time.Time { return now })}, opts...)

	r, err := New(context.Background(), testConfig(), signer, opts...)
	if err != nil {
		t.Fatal(err)
	}

	return r
}

func principal(now time.Time) *core.Principal {
	p := coretest.Principal("alice")
	p.ExpiresAt = now.Add(time.Hour)
	p.Attributes = map[string]core.Attr{
		"dept": {Set: []string{"eng", "ops"}, IsSet: true},
		"tier": {String: "gold"},
		"iss":  {String: "https://evil.example.com"},
	}

	return p
}

// verify fetches the JWKS from the handler and verifies token against it.
func verify(t *testing.T, r *Relay, token string) (map[string]any, jose.Header) {
	t.Helper()

	_, jwksPath := r.Paths()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, jwksPath, nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("jwks status %d", rec.Code)
	}

	var set jose.JSONWebKeySet

	err := json.Unmarshal(rec.Body.Bytes(), &set)
	if err != nil {
		t.Fatal(err)
	}

	sig, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256, jose.ES256})
	if err != nil {
		t.Fatal(err)
	}

	hdr := sig.Signatures[0].Header

	keys := set.Key(hdr.KeyID)
	if len(keys) != 1 {
		t.Fatalf("kid %q: %d keys in the JWKS", hdr.KeyID, len(keys))
	}

	payload, err := sig.Verify(keys[0])
	if err != nil {
		t.Fatalf("signature does not verify against the JWKS: %v", err)
	}

	var claims map[string]any

	err = json.Unmarshal(payload, &claims)
	if err != nil {
		t.Fatal(err)
	}

	return claims, hdr
}

func TestTokenVerifiesAndClaims(t *testing.T) {
	t.Parallel()

	for _, alg := range []string{AlgRS256, AlgES256} {
		t.Run(alg, func(t *testing.T) {
			t.Parallel()

			now := time.Unix(1_800_000_000, 0)
			r := newRelay(t, alg, now)
			p := principal(now)

			token, exp, err := r.Token(context.Background(), p, core.Hop{
				Audience:   testHopAud,
				Scopes:     []string{"toolset:use", "agent:use"},
				Attributes: []string{"dept", "tier", "absent"},
			})
			if err != nil {
				t.Fatal(err)
			}

			claims, hdr := verify(t, r, token)

			if hdr.Algorithm != alg || hdr.ExtraHeaders[jose.HeaderType] != "JWT" || hdr.KeyID == "" {
				t.Errorf("header: %+v", hdr)
			}

			want := map[string]any{
				"iss":   testPublicURL + "/relay",
				"aud":   testHopAud,
				"scope": "toolset:use agent:use",
				"tier":  "gold",
				"iat":   float64(now.Unix()),
				"exp":   float64(now.Add(MaxTTL).Unix()),
			}
			for k, v := range want {
				if claims[k] != v {
					t.Errorf("claim %s = %v, want %v", k, claims[k], v)
				}
			}

			if !exp.Equal(now.Add(MaxTTL)) {
				t.Errorf("expiry %v", exp)
			}

			dept, _ := claims["dept"].([]any)
			if len(dept) != 2 || dept[0] != "eng" || dept[1] != "ops" {
				t.Errorf("dept = %v", claims["dept"])
			}

			if _, ok := claims["absent"]; ok {
				t.Error("an unmapped attribute became a claim")
			}

			sub, _ := claims["sub"].(string)
			act, _ := claims["act"].(map[string]any)
			actSub, _ := act["sub"].(string)

			if !strings.HasPrefix(sub, "p_") || !strings.HasPrefix(actSub, "a_") {
				t.Errorf("sub %q act %v", sub, claims["act"])
			}

			if jti, _ := claims["jti"].(string); len(jti) < 32 {
				t.Errorf("jti %q", claims["jti"])
			}

			// Nothing raw leaves: not the subject, the actor, the owner key
			// or the partition.
			raw, _ := json.Marshal(claims)
			for _, secret := range []string{p.Subject, p.Actor, p.OwnerKey, p.UserKey, p.TokenID} {
				if strings.Contains(string(raw), secret) {
					t.Errorf("claims contain %q", secret)
				}
			}
		})
	}
}

func TestSubjectDerivation(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	r := newRelay(t, AlgES256, now)
	p := principal(now)

	claimsOf := func(p *core.Principal, aud string) map[string]any {
		token, _, err := r.Token(context.Background(), p, core.Hop{Audience: aud})
		if err != nil {
			t.Fatal(err)
		}

		claims, _ := verify(t, r, token)

		return claims
	}

	a1 := claimsOf(p, testHopAud)
	a2 := claimsOf(p, testHopAud)
	b := claimsOf(p, "https://harness.example.com")

	if a1["sub"] != a2["sub"] {
		t.Error("sub is not stable for one hop")
	}

	if a1["jti"] == a2["jti"] {
		t.Error("jti repeats")
	}

	if a1["sub"] == b["sub"] {
		t.Error("two hops can correlate sub")
	}

	if a1["act"].(map[string]any)["sub"] == b["act"].(map[string]any)["sub"] {
		t.Error("two hops can correlate act.sub")
	}

	// The same user without an agent: same sub, no act.
	user := principal(now)
	user.Kind, user.Actor = core.KindUser, ""

	u := claimsOf(user, testHopAud)
	if u["sub"] != a1["sub"] {
		t.Error("a user and their agent differ in sub")
	}

	if _, ok := u["act"]; ok {
		t.Error("a user token has act")
	}

	// A workload: no act, and never the sub of a user with the same subject.
	wl := principal(now)
	wl.Kind, wl.Actor = core.KindWorkload, ""

	w := claimsOf(wl, testHopAud)
	if _, ok := w["act"]; ok {
		t.Error("a workload token has act")
	}

	if w["sub"] == a1["sub"] {
		t.Error("a workload shares a user's sub")
	}

	// Another partition or issuer is another subject.
	other := principal(now)
	other.Partition = []string{"p2"}

	if claimsOf(other, testHopAud)["sub"] == a1["sub"] {
		t.Error("sub ignores the partition")
	}

	other = principal(now)
	other.Issuer = "https://other.example.com"

	if claimsOf(other, testHopAud)["sub"] == a1["sub"] {
		t.Error("sub ignores the issuer")
	}
}

func TestExpiryRules(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	r := newRelay(t, AlgES256, now)
	hop := core.Hop{Audience: testHopAud}

	// The principal's token ends first.
	p := principal(now)
	p.ExpiresAt = now.Add(90 * time.Second)

	token, exp, err := r.Token(context.Background(), p, hop)
	if err != nil {
		t.Fatal(err)
	}

	claims, _ := verify(t, r, token)
	if !exp.Equal(p.ExpiresAt) || claims["exp"] != float64(p.ExpiresAt.Unix()) {
		t.Errorf("exp %v, claim %v, want %v", exp, claims["exp"], p.ExpiresAt)
	}

	// Expired, exactly at expiry, and with less than a second left.
	for _, left := range []time.Duration{-time.Second, 0, 500 * time.Millisecond} {
		p.ExpiresAt = now.Add(left)

		_, _, err = r.Token(context.Background(), p, hop)
		if !core.IsCode(err, core.CodeUnauthenticated) {
			t.Errorf("%s left: err = %v, want unauthenticated", left, err)
		}

		_, _, err = r.STSToken(context.Background(), p, "o_abc")
		if !core.IsCode(err, core.CodeUnauthenticated) {
			t.Errorf("%s left: STS err = %v, want unauthenticated", left, err)
		}
	}

	_, _, err = r.Token(context.Background(), nil, hop)
	if !core.IsCode(err, core.CodeUnauthenticated) {
		t.Errorf("nil principal: %v", err)
	}

	// A configured TTL shortens, and can never lengthen.
	cfg := testConfig()
	cfg.Relay.MaxTTL = config.Duration(time.Minute)

	signer, _ := NewDevSigner(AlgES256)

	short, err := New(context.Background(), cfg, signer, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	_, exp, err = short.Token(context.Background(), principal(now), hop)
	if err != nil || !exp.Equal(now.Add(time.Minute)) {
		t.Errorf("exp %v err %v", exp, err)
	}

	cfg.Relay.MaxTTL = config.Duration(time.Hour)

	_, err = New(context.Background(), cfg, signer)
	if err == nil {
		t.Error("max_ttl above five minutes accepted")
	}
}

func TestAudienceRefusal(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	r := newRelay(t, AlgES256, now)

	for _, aud := range []string{
		"", testPublicURL, testPublicURL + "/", testIssuerAud, testIssuerAud + "/",
		testPublicURL + "/relay", STSAudience,
	} {
		_, _, err := r.Token(context.Background(), principal(now), core.Hop{Audience: aud})
		if err == nil {
			t.Errorf("audience %q accepted", aud)
		}
	}
}

func TestReservedClaims(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	r := newRelay(t, AlgES256, now)
	p := principal(now)

	names := []string{
		"iss", "aud", "sub", "act", "scope", "iat", "exp", "nbf", "jti",
		ClaimAWSTags, ClaimAWSSourceIdentity, "https://aws.amazon.com/tags/principal_tags/Project",
	}
	for _, name := range names {
		p.Attributes[name] = core.Attr{String: "forged"}

		_, _, err := r.Token(context.Background(), p, core.Hop{Audience: testHopAud, Attributes: []string{name}})
		if err == nil {
			t.Errorf("attribute %q overrode a reserved claim", name)
		}
	}
}

func TestSetEncoding(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	r := newRelay(t, AlgES256, now,
		WithSetEncoding(testHopAud, SetSpace), WithSetEncoding("https://comma.example.com", SetComma))

	for aud, want := range map[string]string{testHopAud: "eng ops", "https://comma.example.com": "eng,ops"} {
		token, _, err := r.Token(context.Background(), principal(now), core.Hop{Audience: aud, Attributes: []string{"dept"}})
		if err != nil {
			t.Fatal(err)
		}

		claims, _ := verify(t, r, token)
		if claims["dept"] != want {
			t.Errorf("%s: dept = %v, want %q", aud, claims["dept"], want)
		}
	}
}

// A toolset's set_encoding is the encoding of its gateway's audience.
func TestSetEncodingFromToolsetConfig(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)

	cfg := testConfig()
	cfg.Toolsets = []config.Toolset{
		{Name: "a", Audience: "gateway-space", SetEncoding: config.SetEncodingSpace},
		{Name: "b", Audience: "gateway-comma", SetEncoding: config.SetEncodingComma},
		{Name: "c", Audience: "gateway-array", SetEncoding: config.SetEncodingArray},
		{Name: "d", Audience: "gateway-default"},
	}

	signer, err := NewDevSigner(AlgES256)
	if err != nil {
		t.Fatal(err)
	}

	r, err := New(context.Background(), cfg, signer, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"gateway-space": `"eng ops"`, "gateway-comma": `"eng,ops"`,
		"gateway-array": `["eng","ops"]`, "gateway-default": `["eng","ops"]`,
	}
	for aud, w := range want {
		token, _, err := r.Token(context.Background(), principal(now), core.Hop{Audience: aud, Attributes: []string{"dept"}})
		if err != nil {
			t.Fatal(err)
		}

		claims, _ := verify(t, r, token)

		got, _ := json.Marshal(claims["dept"])
		if string(got) != w {
			t.Errorf("%s: dept = %s, want %s", aud, got, w)
		}
	}
}

func TestSTSToken(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	r := newRelay(t, AlgRS256, now)
	p := principal(now)
	p.AWSTags = map[string]string{"Project": "p1", "Department": "eng"}

	token, _, err := r.STSToken(context.Background(), p, "o_0123")
	if err != nil {
		t.Fatal(err)
	}

	claims, _ := verify(t, r, token)

	if claims["aud"] != STSAudience || claims[ClaimAWSSourceIdentity] != "o_0123" {
		t.Errorf("claims: %v", claims)
	}

	raw, _ := json.Marshal(claims[ClaimAWSTags])
	if string(raw) != `{"principal_tags":{"Department":["eng"],"Project":["p1"]}}` {
		t.Errorf("tags claim: %s", raw)
	}

	if _, ok := claims["scope"]; ok {
		t.Error("an STS token carries scopes")
	}

	// No tags: no tags claim.
	p.AWSTags = nil

	token, _, err = r.STSToken(context.Background(), p, "o_0123")
	if err != nil {
		t.Fatal(err)
	}

	claims, _ = verify(t, r, token)
	if _, ok := claims[ClaimAWSTags]; ok {
		t.Error("empty tags claim")
	}

	// Limits.
	p.AWSTags = map[string]string{"k": strings.Repeat("v", 257)}

	_, _, err = r.STSToken(context.Background(), p, "o_0123")
	if err == nil {
		t.Error("an over-long tag value was accepted")
	}

	_, _, err = r.STSToken(context.Background(), principal(now), "")
	if err == nil {
		t.Error("an empty source identity was accepted")
	}

	// Background.
	token, exp, err := r.BackgroundSTSToken(context.Background(), "bg_0123")
	if err != nil {
		t.Fatal(err)
	}

	claims, _ = verify(t, r, token)
	if claims["sub"] != BackgroundSubject || claims["aud"] != STSAudience ||
		claims[ClaimAWSSourceIdentity] != "bg_0123" || !exp.Equal(now.Add(MaxTTL)) {
		t.Errorf("background claims: %v", claims)
	}

	if _, ok := claims["act"]; ok {
		t.Error("a background token has act")
	}
}

func TestHandler(t *testing.T) {
	t.Parallel()

	r := newRelay(t, AlgRS256, time.Now())
	h := r.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/relay/.well-known/openid-configuration", nil))

	var doc map[string]any

	err := json.Unmarshal(rec.Body.Bytes(), &doc)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("discovery: %d %v", rec.Code, err)
	}

	if doc["issuer"] != testPublicURL+"/relay" || doc["jwks_uri"] != testPublicURL+"/relay/jwks.json" {
		t.Errorf("discovery: %v", doc)
	}

	for _, absent := range []string{"token_endpoint", "authorization_endpoint", "registration_endpoint"} {
		if _, ok := doc[absent]; ok {
			t.Errorf("discovery advertises %s", absent)
		}
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/relay/jwks.json", nil))

	if rec.Header().Get("Cache-Control") == "" {
		t.Error("the JWKS is not cacheable")
	}

	var set struct {
		Keys []map[string]any `json:"keys"`
	}

	err = json.Unmarshal(rec.Body.Bytes(), &set)
	if err != nil || len(set.Keys) != 1 {
		t.Fatalf("jwks: %v %s", err, rec.Body)
	}

	for _, private := range []string{"d", "p", "q", "dp", "dq", "qi"} {
		if _, ok := set.Keys[0][private]; ok {
			t.Errorf("the JWKS publishes private parameter %q", private)
		}
	}

	for path, want := range map[string]int{"/relay/token": 404, "/relay/register": 404, "/": 404} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))

		if rec.Code != want {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/relay/jwks.json", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", rec.Code)
	}
}

func TestECDSADERToRaw(t *testing.T) {
	t.Parallel()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	digest := sha256.Sum256([]byte("header.payload"))

	for range 50 {
		der, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
		if err != nil {
			t.Fatal(err)
		}

		raw, err := ecdsaDERToRaw(der, p256Size)
		if err != nil || len(raw) != 64 {
			t.Fatalf("raw %d bytes, err %v", len(raw), err)
		}

		rr, ss := new(big.Int).SetBytes(raw[:32]), new(big.Int).SetBytes(raw[32:])
		if !ecdsa.Verify(&key.PublicKey, digest[:], rr, ss) {
			t.Fatal("the converted signature does not verify")
		}
	}

	// Short values are left-padded.
	der, _ := asn1.Marshal(struct{ R, S *big.Int }{big.NewInt(1), big.NewInt(258)})

	raw, err := ecdsaDERToRaw(der, p256Size)
	if err != nil || raw[31] != 1 || raw[62] != 1 || raw[63] != 2 || raw[0] != 0 {
		t.Errorf("padding: %x %v", raw, err)
	}

	big33 := new(big.Int).Lsh(big.NewInt(1), 256)
	tooBig, _ := asn1.Marshal(struct{ R, S *big.Int }{big33, big.NewInt(1)})
	zero, _ := asn1.Marshal(struct{ R, S *big.Int }{big.NewInt(0), big.NewInt(1)})

	for name, bad := range map[string][]byte{
		"garbage": []byte("nope"), "trailing": append(append([]byte{}, der...), 0),
		"too big": tooBig, "zero": zero,
	} {
		_, err = ecdsaDERToRaw(bad, p256Size)
		if err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// fakeKMS holds a private key the way KMS does and records the requests.
type fakeKMS struct {
	rsa     *rsa.PrivateKey
	ec      *ecdsa.PrivateKey
	usage   kmstypes.KeyUsageType
	signErr error
	signs   []*kms.SignInput
}

func (f *fakeKMS) GetPublicKey(
	_ context.Context, _ *kms.GetPublicKeyInput, _ ...func(*kms.Options),
) (*kms.GetPublicKeyOutput, error) {
	out := &kms.GetPublicKeyOutput{KeyUsage: f.usage}

	var err error

	if f.rsa != nil {
		out.PublicKey, err = x509.MarshalPKIXPublicKey(&f.rsa.PublicKey)
		out.KeySpec = kmstypes.KeySpecRsa2048
		out.SigningAlgorithms = []kmstypes.SigningAlgorithmSpec{
			kmstypes.SigningAlgorithmSpecRsassaPkcs1V15Sha256, kmstypes.SigningAlgorithmSpecRsassaPssSha256,
		}
	} else {
		out.PublicKey, err = x509.MarshalPKIXPublicKey(&f.ec.PublicKey)
		out.KeySpec = kmstypes.KeySpecEccNistP256
		out.SigningAlgorithms = []kmstypes.SigningAlgorithmSpec{kmstypes.SigningAlgorithmSpecEcdsaSha256}
	}

	return out, err
}

func (f *fakeKMS) Sign(_ context.Context, in *kms.SignInput, _ ...func(*kms.Options)) (*kms.SignOutput, error) {
	f.signs = append(f.signs, in)

	if f.signErr != nil {
		return nil, f.signErr
	}

	var (
		sig []byte
		err error
	)

	if f.rsa != nil {
		sig, err = rsa.SignPKCS1v15(rand.Reader, f.rsa, crypto.SHA256, in.Message)
	} else {
		sig, err = ecdsa.SignASN1(rand.Reader, f.ec, in.Message)
	}

	return &kms.SignOutput{Signature: sig}, err
}

func TestKMSSigner(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, configured, alg string
		fake                  *fakeKMS
		spec                  kmstypes.SigningAlgorithmSpec
	}{
		{"rsa", AlgRS256, AlgRS256, &fakeKMS{rsa: rsaKey}, kmstypes.SigningAlgorithmSpecRsassaPkcs1V15Sha256},
		{"ec", AlgES256, AlgES256, &fakeKMS{ec: ecKey}, kmstypes.SigningAlgorithmSpecEcdsaSha256},
		{"ec inferred", "", AlgES256, &fakeKMS{ec: ecKey}, kmstypes.SigningAlgorithmSpecEcdsaSha256},
	}

	now := time.Unix(1_800_000_000, 0)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tc.fake.usage = kmstypes.KeyUsageTypeSignVerify

			signer, err := NewKMSSigner(context.Background(), tc.fake, "alias/relay", tc.configured)
			if err != nil {
				t.Fatal(err)
			}

			if signer.Algorithm() != tc.alg {
				t.Fatalf("algorithm %s", signer.Algorithm())
			}

			r, err := New(context.Background(), testConfig(), signer, WithClock(func() time.Time { return now }))
			if err != nil {
				t.Fatal(err)
			}

			token, _, err := r.Token(context.Background(), principal(now), core.Hop{Audience: testHopAud})
			if err != nil {
				t.Fatal(err)
			}

			verify(t, r, token)

			in := tc.fake.signs[0]
			if *in.KeyId != "alias/relay" || in.SigningAlgorithm != tc.spec ||
				in.MessageType != kmstypes.MessageTypeDigest || len(in.Message) != sha256.Size {
				t.Errorf("sign input: %+v", in)
			}

			// A KMS failure is an error, never an unsigned token.
			tc.fake.signErr = errors.New("throttled")

			token, _, err = r.Token(context.Background(), principal(now), core.Hop{Audience: testHopAud})
			if !core.IsCode(err, core.CodeUnavailable) || token != "" {
				t.Errorf("token %q err %v", token, err)
			}
		})
	}

	// Mismatches are refused at startup.
	_, err = NewKMSSigner(context.Background(), &fakeKMS{rsa: rsaKey, usage: kmstypes.KeyUsageTypeSignVerify}, "k", AlgES256)
	if err == nil {
		t.Error("ES256 with an RSA key accepted")
	}

	_, err = NewKMSSigner(context.Background(), &fakeKMS{ec: ecKey, usage: kmstypes.KeyUsageTypeEncryptDecrypt}, "k", "")
	if err == nil {
		t.Error("a key that cannot sign was accepted")
	}

	_, err = NewKMSSigner(context.Background(), &fakeKMS{ec: ecKey}, "", "")
	if err == nil {
		t.Error("an empty key id was accepted")
	}
}

func TestSignerFromConfigDev(t *testing.T) {
	t.Parallel()

	cfg := testConfig()
	cfg.Relay.Algorithm = AlgES256

	signer, err := SignerFromConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := signer.(*DevSigner); !ok || signer.Algorithm() != AlgES256 {
		t.Errorf("signer %T %s", signer, signer.Algorithm())
	}
}
