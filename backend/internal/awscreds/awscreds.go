// Package awscreds carries a verified identity into AWS IAM: layer 1 of
// docs/architecture.zh.md §5.7. Every AgentCore call is made with a role
// session obtained here, which holds the principal's mapped session tags and
// a source identity derived from the owner key, so that CloudTrail attributes
// the call to one owner and IAM policies can condition on the tags.
//
// Three credential modes (aws.credential_mode):
//
//   - web_identity (default): a relay token for sts.amazonaws.com is
//     exchanged with sts:AssumeRoleWithWebIdentity. AWS itself verifies the
//     token; the pod's own role is not used and needs no AgentCore or STS
//     permission.
//   - assume_role: the documented fallback. The pod role calls sts:AssumeRole
//     and passes the tags and the source identity; AWS trusts what the pod
//     states.
//   - ambient: the process's default credential chain, unchanged. AWS sees no
//     caller identity. Local development only.
//
// A failed exchange is an error. There is no path from a failure to the
// pod's own credentials.
//
// UNVERIFIED (architecture §12 item 1): the web_identity path has not been
// run against a real account (signing algorithm, latency, CloudTrail source
// identity). UNVERIFIED (architecture §12 item 2): whether AgentCore resources
// honour aws:PrincipalTag conditions.
package awscreds

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	// minSessionDuration is the shortest role session STS grants, and the
	// one requested by default.
	minSessionDuration = 15 * time.Minute
	// maxCacheLifetime bounds how long any exchanged session is reused.
	maxCacheLifetime = 15 * time.Minute
	// expiryMargin is how long before the STS expiry a session stops being
	// handed out, so that a call started with it can still finish.
	expiryMargin = time.Minute
	// exchangeTimeout bounds one exchange, which runs detached from the
	// request that started it because other requests may be waiting on it.
	exchangeTimeout = 30 * time.Second
	// defaultMaxEntries bounds the cache.
	defaultMaxEntries = 4096

	// credentialSource is aws.Credentials.Source of every session.
	credentialSource = "agentbox/awscreds"

	// ActionAssumeRole is the action of the audit record of an exchange.
	ActionAssumeRole core.Action = "aws:assume_role"
	// ResourceRole is the resource type of that record; its id is the role.
	ResourceRole = "AWSRole"
)

// TokenSource mints the relay tokens exchanged at STS. *relay.Relay
// implements it. It may be nil outside web_identity mode.
type TokenSource interface {
	// STSToken is a token for sts.amazonaws.com carrying the principal's
	// session tags and the source identity.
	STSToken(ctx context.Context, p *core.Principal, sourceIdentity string) (string, time.Time, error)
	// BackgroundSTSToken is the reaper's token: no principal, a subject that
	// marks it as background.
	BackgroundSTSToken(ctx context.Context, sourceIdentity string) (string, time.Time, error)
}

// STS is the part of the STS API used. *sts.Client implements it.
type STS interface {
	AssumeRoleWithWebIdentity(
		ctx context.Context, in *sts.AssumeRoleWithWebIdentityInput, opts ...func(*sts.Options),
	) (*sts.AssumeRoleWithWebIdentityOutput, error)
	AssumeRole(ctx context.Context, in *sts.AssumeRoleInput, opts ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// Sessions implements core.AWSSessions.
type Sessions struct {
	region          string
	mode            string
	dataRole        string
	maintenanceRole string
	duration        time.Duration
	policy          string

	tokens  TokenSource
	auditor core.Auditor
	sts     STS
	// ambient is the default-chain configuration, set in ambient mode only.
	ambient *aws.Config
	now     func() time.Time
	log     *slog.Logger
	cache   *cache
}

var _ core.AWSSessions = (*Sessions)(nil)

// Option adjusts Sessions.
type Option func(*Sessions)

// WithSTS replaces the STS client. For tests.
func WithSTS(client STS) Option { return func(s *Sessions) { s.sts = client } }

// WithAmbientConfig replaces the default-chain configuration used in ambient
// mode. For tests.
func WithAmbientConfig(cfg aws.Config) Option { return func(s *Sessions) { s.ambient = &cfg } }

// WithClock replaces the clock. For tests.
func WithClock(now func() time.Time) Option { return func(s *Sessions) { s.now = now } }

// WithLogger sets the logger. Default slog.Default().
func WithLogger(l *slog.Logger) Option { return func(s *Sessions) { s.log = l } }

// WithMaxEntries bounds the number of cached sessions. Default 4096.
func WithMaxEntries(n int) Option { return func(s *Sessions) { s.cache.max = n } }

// WithSessionPolicy attaches an inline session policy to every data plane
// session, narrowing the role further. Its digest is part of the cache key.
func WithSessionPolicy(policy string) Option { return func(s *Sessions) { s.policy = policy } }

// New builds the sessions for the configured credential mode. tokens is
// required in web_identity mode.
func New(
	ctx context.Context, cfg *config.Config, tokens TokenSource, auditor core.Auditor, opts ...Option,
) (*Sessions, error) {
	if cfg == nil || auditor == nil {
		return nil, errors.New("awscreds: a configuration and an auditor are required")
	}

	s := &Sessions{
		region:          cfg.AWS.Region,
		mode:            cfg.AWS.CredentialMode,
		dataRole:        cfg.AWS.DataPlaneRoleARN,
		maintenanceRole: cfg.AWS.MaintenanceRoleARN,
		duration:        max(cfg.AWS.SessionDuration.Or(minSessionDuration), minSessionDuration),
		tokens:          tokens,
		auditor:         auditor,
		now:             time.Now,
		log:             slog.Default(),
		cache:           newCache(defaultMaxEntries),
	}
	if s.mode == "" {
		s.mode = config.CredentialWebIdentity
	}

	for _, opt := range opts {
		opt(s)
	}

	if s.region == "" {
		return nil, errors.New("awscreds: aws.region is required")
	}

	switch s.mode {
	case config.CredentialWebIdentity:
		if tokens == nil {
			return nil, errors.New("awscreds: web_identity mode needs the relay")
		}

		if s.dataRole == "" {
			return nil, errors.New("awscreds: aws.data_plane_role_arn is required")
		}

		if s.sts == nil {
			// The exchange is authenticated by the relay token alone. The
			// pod's credentials are deliberately not loaded here.
			s.sts = sts.NewFromConfig(aws.Config{Region: s.region, Credentials: aws.AnonymousCredentials{}})
		}
	case config.CredentialAssumeRole:
		if s.dataRole == "" {
			return nil, errors.New("awscreds: aws.data_plane_role_arn is required")
		}

		if s.sts == nil {
			pod, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(s.region))
			if err != nil {
				return nil, fmt.Errorf("awscreds: load AWS configuration: %w", err)
			}

			s.sts = sts.NewFromConfig(pod)
		}
	case config.CredentialAmbient:
		if s.ambient == nil {
			amb, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(s.region))
			if err != nil {
				return nil, fmt.Errorf("awscreds: load AWS configuration: %w", err)
			}

			s.ambient = &amb
		}

		s.log.Warn("aws.credential_mode is \"ambient\": AWS calls use the process's own credentials, " +
			"carry no session tags and no source identity, and cannot be attributed to a caller. " +
			"Local development only; never deploy this mode.")
	default:
		return nil, fmt.Errorf("awscreds: unknown aws.credential_mode %q", s.mode)
	}

	return s, nil
}

// Region implements core.AWSSessions.
func (s *Sessions) Region() string { return s.region }

// SourceIdentity implements core.AWSSessions: an opaque digest of the full
// owner key. It is 66 characters of [a-z0-9_], inside what STS accepts (2 to
// 256 characters of alphanumerics, underscore and ". , + = @ -", not
// starting with "aws:").
func (s *Sessions) SourceIdentity(p *core.Principal) string {
	if p == nil {
		return ""
	}

	return "o_" + ownerDigest(p.OwnerKey)
}

// backgroundSourceIdentity marks a reaper session and still names the owner:
// its digest part equals the one in the owner's own source identity.
func backgroundSourceIdentity(ownerKey string) string {
	return "bg_" + ownerDigest(ownerKey)
}

func ownerDigest(ownerKey string) string {
	sum := sha256.Sum256([]byte("agentbox/awscreds/source-identity\x00" + ownerKey))

	return hex.EncodeToString(sum[:])
}

// sessionName is a RoleSessionName (2 to 64 characters): derived from the
// source identity, so it is opaque too.
func sessionName(sourceIdentity string) string {
	sum := sha256.Sum256([]byte("agentbox/awscreds/session-name\x00" + sourceIdentity))

	return "agentbox-" + hex.EncodeToString(sum[:16])
}

// Config implements core.AWSSessions. The credentials of the returned config
// are bound to p: they are refreshed through the cache while p's token is
// valid and refused afterwards.
func (s *Sessions) Config(ctx context.Context, p *core.Principal) (aws.Config, error) {
	if p == nil {
		return aws.Config{}, core.Unauthenticated("no verified access token")
	}

	if p.Expired(s.now()) {
		return aws.Config{}, core.Unauthenticated("access token expired")
	}

	if s.mode == config.CredentialAmbient {
		return s.ambient.Copy(), nil
	}

	return s.config(ctx, &request{
		roleARN:        s.dataRole,
		ownerKey:       p.OwnerKey,
		sourceIdentity: s.SourceIdentity(p),
		tags:           p.AWSTags,
		policy:         s.policy,
		principal:      p,
	})
}

// Maintenance implements core.AWSSessions: a session on the maintenance role
// for the reaper. CloudTrail shows it as background work for ownerKey.
func (s *Sessions) Maintenance(ctx context.Context, ownerKey string) (aws.Config, error) {
	if ownerKey == "" {
		return aws.Config{}, core.Internal(errors.New("awscreds: maintenance needs an owner key"))
	}

	if s.mode == config.CredentialAmbient {
		return s.ambient.Copy(), nil
	}

	if s.maintenanceRole == "" {
		return aws.Config{}, core.Internal(errors.New("awscreds: aws.maintenance_role_arn is not configured"))
	}

	return s.config(ctx, &request{
		roleARN:        s.maintenanceRole,
		ownerKey:       ownerKey,
		sourceIdentity: backgroundSourceIdentity(ownerKey),
	})
}

// config exchanges once, so that a failure surfaces here, and returns a
// config whose provider goes through the same cache on every retrieval.
func (s *Sessions) config(ctx context.Context, req *request) (aws.Config, error) {
	_, err := s.credentials(ctx, req)
	if err != nil {
		return aws.Config{}, err
	}

	return aws.Config{
		Region: s.region,
		Credentials: aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			return s.credentials(ctx, req)
		}),
	}, nil
}

// request is the full authorization context of one role session. Every field
// but principal is part of the cache key.
type request struct {
	roleARN        string
	ownerKey       string
	sourceIdentity string
	tags           map[string]string
	policy         string
	// principal is nil for a background session.
	principal *core.Principal
}

// sortedTags returns the session tags ordered by key.
func (r *request) sortedTags() []ststypes.Tag {
	keys := make([]string, 0, len(r.tags))
	for k := range r.tags {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	tags := make([]ststypes.Tag, 0, len(keys))
	for _, k := range keys {
		tags = append(tags, ststypes.Tag{Key: aws.String(k), Value: aws.String(r.tags[k])})
	}

	return tags
}

// key digests everything that makes two sessions different. Lengths are
// hashed with the values, so no two contexts share a key.
func (r *request) key() string {
	h := sha256.New()

	put := func(v string) {
		var n [8]byte

		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}

	policy := sha256.Sum256([]byte(r.policy))

	put(r.roleARN)
	put(r.ownerKey)
	put(r.sourceIdentity)
	put(string(policy[:]))

	for _, tag := range r.sortedTags() {
		put(*tag.Key)
		put(*tag.Value)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// credentials returns the session of req from the cache or by one exchange
// shared by all concurrent callers. It never serves an expired principal.
func (s *Sessions) credentials(ctx context.Context, req *request) (aws.Credentials, error) {
	now := s.now()
	if req.principal != nil && req.principal.Expired(now) {
		return aws.Credentials{}, core.Unauthenticated("access token expired")
	}

	creds, err := s.cache.get(ctx, req.key(), now, func() (aws.Credentials, error) {
		// Detached: the result is shared, so one caller going away must not
		// fail the others.
		xctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exchangeTimeout)
		defer cancel()

		return s.exchange(xctx, req)
	})
	if err != nil {
		return aws.Credentials{}, err
	}

	// The SDK may hold on to credentials until Expires: never past the
	// access token.
	if req.principal != nil && req.principal.ExpiresAt.Before(creds.Expires) {
		creds.Expires = req.principal.ExpiresAt
	}

	return creds, nil
}

// exchange obtains a new role session and writes the audit record.
func (s *Sessions) exchange(ctx context.Context, req *request) (aws.Credentials, error) {
	var (
		out       *ststypes.Credentials
		requestID string
		err       error
	)

	if s.mode == config.CredentialAssumeRole {
		out, requestID, err = s.assumeRole(ctx, req)
	} else {
		out, requestID, err = s.assumeRoleWithWebIdentity(ctx, req)
	}

	now := s.now()

	var creds aws.Credentials

	if err == nil {
		creds, err = s.usable(out, now)
	}

	ev := core.AuditEvent{
		Time:           now,
		RequestID:      core.RequestID(ctx),
		Principal:      req.principal,
		Action:         ActionAssumeRole,
		Resource:       core.Resource{Type: ResourceRole, ID: req.roleARN},
		Outcome:        core.OutcomeOK,
		AWSTarget:      req.roleARN,
		SourceIdentity: req.sourceIdentity,
		AWSRequestID:   requestID,
	}
	if req.principal == nil {
		ev.OwnerKey, ev.Background = req.ownerKey, true
	}

	if err != nil {
		ev.Outcome, ev.Reason = core.OutcomeError, reason(err)
	}

	s.auditor.Record(ctx, ev)

	if err != nil {
		if _, ok := errors.AsType[*core.Error](err); ok {
			return aws.Credentials{}, err
		}

		// Never continue on other credentials: the call fails.
		return aws.Credentials{}, core.Unavailable("AWS credentials are unavailable", time.Second, err)
	}

	return creds, nil
}

// usable converts the STS credentials and sets when they stop being served:
// a margin before their expiry, and at most the cache lifetime from now.
func (s *Sessions) usable(out *ststypes.Credentials, now time.Time) (aws.Credentials, error) {
	if out == nil || out.AccessKeyId == nil || out.SecretAccessKey == nil || out.SessionToken == nil ||
		out.Expiration == nil {
		return aws.Credentials{}, errors.New("awscreds: STS returned incomplete credentials")
	}

	expires := out.Expiration.Add(-expiryMargin)
	if limit := now.Add(maxCacheLifetime); limit.Before(expires) {
		expires = limit
	}

	if !expires.After(now) {
		return aws.Credentials{}, errors.New("awscreds: STS returned credentials that are about to expire")
	}

	return aws.Credentials{
		AccessKeyID:     *out.AccessKeyId,
		SecretAccessKey: *out.SecretAccessKey,
		SessionToken:    *out.SessionToken,
		Source:          credentialSource,
		CanExpire:       true,
		Expires:         expires,
	}, nil
}

func (s *Sessions) durationSeconds() *int32 {
	return aws.Int32(int32(s.duration / time.Second)) //nolint:gosec // bounded by config validation
}

func (s *Sessions) assumeRoleWithWebIdentity(ctx context.Context, req *request) (*ststypes.Credentials, string, error) {
	var (
		token string
		err   error
	)

	// The tags and the source identity travel inside the token, where AWS
	// verifies them; the request has no parameter for either.
	if req.principal != nil {
		token, _, err = s.tokens.STSToken(ctx, req.principal, req.sourceIdentity)
	} else {
		token, _, err = s.tokens.BackgroundSTSToken(ctx, req.sourceIdentity)
	}

	if err != nil {
		return nil, "", err
	}

	in := &sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          aws.String(req.roleARN),
		RoleSessionName:  aws.String(sessionName(req.sourceIdentity)),
		WebIdentityToken: aws.String(token),
		DurationSeconds:  s.durationSeconds(),
	}
	if req.policy != "" {
		in.Policy = aws.String(req.policy)
	}

	out, err := s.sts.AssumeRoleWithWebIdentity(ctx, in)
	if err != nil {
		return nil, requestIDOf(err), fmt.Errorf("sts:AssumeRoleWithWebIdentity: %w", err)
	}

	id, _ := awsmiddleware.GetRequestIDMetadata(out.ResultMetadata)

	return out.Credentials, id, nil
}

func (s *Sessions) assumeRole(ctx context.Context, req *request) (*ststypes.Credentials, string, error) {
	in := &sts.AssumeRoleInput{
		RoleArn:         aws.String(req.roleARN),
		RoleSessionName: aws.String(sessionName(req.sourceIdentity)),
		SourceIdentity:  aws.String(req.sourceIdentity),
		Tags:            req.sortedTags(),
		DurationSeconds: s.durationSeconds(),
	}
	if req.policy != "" {
		in.Policy = aws.String(req.policy)
	}

	out, err := s.sts.AssumeRole(ctx, in)
	if err != nil {
		return nil, requestIDOf(err), fmt.Errorf("sts:AssumeRole: %w", err)
	}

	id, _ := awsmiddleware.GetRequestIDMetadata(out.ResultMetadata)

	return out.Credentials, id, nil
}

// requestIDOf returns the AWS request id of a failed call, when it got as far
// as a response.
func requestIDOf(err error) string {
	var withID interface{ ServiceRequestID() string }
	if errors.As(err, &withID) {
		return withID.ServiceRequestID()
	}

	return ""
}

// reason is a short machine-readable cause for the audit record: the AWS
// error code when there is one. Never the error text.
func reason(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return "sts:" + api.ErrorCode()
	}

	if ce, ok := errors.AsType[*core.Error](err); ok && ce.Code == core.CodeUnauthenticated {
		return "token_expired"
	}

	return "exchange_failed"
}
