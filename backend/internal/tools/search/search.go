// Package search is the web search capability: AgentCore Web Search
// (InvokeWebSearch) behind agentbox's authorization, rate limit and the
// administrator's domain lists (docs/architecture.zh.md §6.3).
//
// One Service serves every entrance: the agentbox.v1.SearchService RPC
// (Register) and the MCP tool web_search ((*Service).Tools). Each call
//
//  1. takes the verified principal from the context and refuses an expired one,
//  2. refuses when the capability is disabled,
//  3. checks scope search:use and policy (search:query on Search::"web"),
//  4. validates the request,
//  5. takes a token from the principal's quota-key bucket,
//  6. merges the administrator's domain lists into the caller's, and
//  7. calls InvokeWebSearch with the principal's tagged AWS session.
//
// The administrator's lists never appear in a result or an error: errors
// about domains only ever quote the caller's own input, and error messages
// from AWS (which could echo a merged filter) are not passed on. Results are
// third-party web content and are marked untrusted.
package search

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// Request limits (reference/sources/aws-agentcore-api/API_InvokeWebSearch.md
// and protos/agentbox/v1/search.proto).
const (
	// MaxQueryLen is the longest query, in characters.
	MaxQueryLen = 200
	// DefaultMaxResults is used when the caller sets none. The API's own
	// default is 25; agentbox follows the MCP connector's 10 to keep model
	// context small.
	DefaultMaxResults = 10
	// MaxMaxResults is the most results one query can return.
	MaxMaxResults = 25
	// MaxCallerDomains is the most domains a caller may send per list.
	MaxCallerDomains = 50
	// maxSentDomains is the most domains Web Search accepts per list.
	maxSentDomains = 100
)

// WebSearchID is the AWS-managed web search tool.
const WebSearchID = "web-search.v1"

// SupportedRegions are the regions where the Web Search API exists
// (reference/sources/aws-agentcore-devguide/web-search-api.md, "Regions").
var SupportedRegions = []string{
	"us-east-1", "us-east-2", "us-west-2", "ap-southeast-2", "ap-northeast-1", "eu-west-1",
}

// policyResource is the single Cedar resource of web search.
var policyResource = core.Resource{Type: core.ResourceSearch, ID: "web"}

// Request is one query as a caller states it. It has no identity field: who
// is searching comes only from the principal in the context.
type Request struct {
	// Query is the text to search for, 1 to 200 characters.
	Query string
	// MaxResults is 1 to 25; 0 means DefaultMaxResults.
	MaxResults int
	// IncludeDomains restricts results to these domains (and subdomains).
	// The administrator's include list, if any, is never widened by it.
	IncludeDomains []string
	// ExcludeDomains removes results from these domains (and subdomains).
	ExcludeDomains []string
	// PublishedAfter and PublishedBefore bound the publication time,
	// inclusive. Zero means unbounded.
	PublishedAfter  time.Time
	PublishedBefore time.Time
	// Country is an ISO 3166-1 alpha-2 code, such as "US". Optional.
	Country string
}

// Result is one web page. Every field is untrusted third-party content.
type Result struct {
	Title string `json:"title,omitempty"`
	URL   string `json:"url,omitempty"`
	Text  string `json:"text"`
	// PublishedAt is zero when the publication time is not known.
	PublishedAt time.Time `json:"published_at,omitzero"`
}

// Client is the part of the AgentCore data plane client this package uses.
// *bedrockagentcore.Client implements it.
type Client interface {
	InvokeWebSearch(
		ctx context.Context, in *bedrockagentcore.InvokeWebSearchInput, optFns ...func(*bedrockagentcore.Options),
	) (*bedrockagentcore.InvokeWebSearchOutput, error)
}

// ClientFactory builds a client from the principal's AWS config.
type ClientFactory func(cfg aws.Config) Client

// Option configures a Service.
type Option func(*Service)

// WithClientFactory replaces the AgentCore client, for tests.
func WithClientFactory(f ClientFactory) Option {
	return func(s *Service) { s.newClient = f }
}

// WithLogger sets the logger. Default slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(s *Service) { s.log = l }
}

// WithClock sets the clock used for token expiry. Default time.Now.
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// Service runs web searches for verified principals.
type Service struct {
	enabled   bool
	admin     adminLists
	perSecond float64
	burst     int
	roleARN   string

	store     core.Store
	authz     core.Authorizer
	aws       core.AWSSessions
	auditor   core.Auditor
	newClient ClientFactory
	log       *slog.Logger
	now       func() time.Time
}

// NewService returns the web search capability. cfg is expected to be
// validated (config.Load); an administrator domain that does not normalise is
// dropped with a warning. A region outside SupportedRegions only logs a
// warning: AWS has the final word, and the list may grow.
func NewService(
	cfg *config.Config, store core.Store, authz core.Authorizer, sessions core.AWSSessions, auditor core.Auditor,
	opts ...Option,
) *Service {
	s := &Service{
		enabled:   cfg.Search.Enabled,
		perSecond: cfg.Quotas.SearchPerSecond,
		burst:     cfg.Quotas.SearchBurst,
		roleARN:   cfg.AWS.DataPlaneRoleARN,
		store:     store,
		authz:     authz,
		aws:       sessions,
		auditor:   auditor,
		log:       slog.Default(),
		now:       time.Now,
	}

	endpoint := cfg.AWS.Endpoint
	s.newClient = func(c aws.Config) Client {
		return bedrockagentcore.NewFromConfig(c, func(o *bedrockagentcore.Options) {
			if endpoint != "" {
				o.BaseEndpoint = aws.String(endpoint)
			}
		})
	}

	for _, opt := range opts {
		opt(s)
	}

	if s.burst <= 0 && s.perSecond > 0 {
		s.burst = max(1, int(math.Ceil(s.perSecond)))
	}

	s.admin = newAdminLists(&cfg.Search, s.log)

	if s.enabled && !slices.Contains(SupportedRegions, cfg.AWS.Region) {
		s.log.Warn("web search: the Web Search API is not documented for this region; calls may fail",
			"region", cfg.AWS.Region, "documented_regions", strings.Join(SupportedRegions, ","))
	}

	return s
}

// Enabled reports whether the capability is turned on.
func (s *Service) Enabled() bool { return s.enabled }

// Search runs one query for the principal in ctx and returns the results in
// ranked order. An empty slice with a nil error is a valid answer: for
// example when the caller's include list lies wholly outside what the
// administrator allows.
func (s *Service) Search(ctx context.Context, req Request) ([]Result, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	if p.Expired(s.now()) {
		return nil, core.Unauthenticated("access token expired")
	}

	if !s.enabled {
		return nil, core.Unsupported("web search is not enabled")
	}

	err = s.authz.Check(ctx, p, core.ActionSearchQuery, policyResource)
	if err != nil {
		return nil, err //nolint:wrapcheck // already a *core.Error for the caller
	}

	q, err := validate(req)
	if err != nil {
		return nil, err
	}

	err = s.rateLimit(ctx, p)
	if err != nil {
		return nil, err
	}

	filter, empty, err := s.admin.merge(p, q.include, q.exclude)
	if err != nil {
		return nil, err
	}

	if empty {
		s.audit(ctx, p, core.OutcomeOK, "empty_domain_intersection", "")

		return []Result{}, nil
	}

	return s.invoke(ctx, p, q, filter)
}

func (s *Service) rateLimit(ctx context.Context, p *core.Principal) error {
	if s.perSecond <= 0 {
		return nil
	}

	ok, retry, err := s.store.Allow(ctx, "search:"+p.QuotaKey, s.perSecond, s.burst)
	if err != nil {
		return core.AsError(err)
	}

	if !ok {
		if retry <= 0 {
			retry = time.Second
		}

		return core.Quota("search rate limit exceeded", retry)
	}

	return nil
}

func (s *Service) invoke(ctx context.Context, p *core.Principal, q query, filter *types.DomainFilter) ([]Result, error) {
	cfg, err := s.aws.Config(ctx, p)
	if err != nil {
		s.audit(ctx, p, core.OutcomeError, "aws_session", "")

		return nil, core.AsError(err)
	}

	in := &bedrockagentcore.InvokeWebSearchInput{
		WebSearchId: aws.String(WebSearchID),
		SearchQuery: aws.String(q.text),
		MaxResults:  aws.Int32(int32(q.maxResults)), //nolint:gosec // validated to 1..25
	}

	var filters types.WebSearchFilters

	if filter != nil {
		filters.DomainFilter = filter
	}

	if !q.after.IsZero() || !q.before.IsZero() {
		pd := &types.PublishedDateFilter{}
		if !q.after.IsZero() {
			pd.PublishedAfter = aws.Time(q.after)
		}

		if !q.before.IsZero() {
			pd.PublishedBefore = aws.Time(q.before)
		}

		filters.PublishedDateFilter = pd
	}

	if filters.DomainFilter != nil || filters.PublishedDateFilter != nil {
		in.Filters = &filters
	}

	if q.country != "" {
		// Measured 2026-12-16 in us-west-2 (architecture §12 item 20):
		// InvokeWebSearch accepts userLocation.country for an ISO 3166-1
		// alpha-2 code and answers ValidationException for a two-letter code
		// that is not a country ("ZZ"). The developer guide's request page,
		// which lists only searchQuery, maxResults and filters, is out of
		// date. It is still sent only when the caller sets a country.
		in.UserLocation = &types.WebSearchUserLocation{Country: aws.String(q.country)}
	}

	out, err := s.newClient(cfg).InvokeWebSearch(ctx, in)
	if err != nil {
		mapped, reason := mapAWSError(err)
		s.audit(ctx, p, core.OutcomeError, reason, requestIDOfError(err))
		s.log.WarnContext(ctx, "web search: InvokeWebSearch failed",
			"request_id", core.RequestID(ctx), "reason", reason, "error", err.Error())

		return nil, mapped
	}

	reqID, _ := awsmiddleware.GetRequestIDMetadata(out.ResultMetadata)
	s.audit(ctx, p, core.OutcomeOK, "", reqID)

	return mapResults(out.Results), nil
}

func mapResults(in []types.WebSearchResult) []Result {
	out := make([]Result, 0, len(in))

	for _, r := range in {
		res := Result{
			Title: aws.ToString(r.Title),
			URL:   aws.ToString(r.Url),
			Text:  aws.ToString(r.Text),
		}

		if r.PublishedAt != nil {
			res.PublishedAt = r.PublishedAt.UTC()
		}

		out = append(out, res)
	}

	return out
}

// audit records the downstream step. The authorization decision itself is
// recorded by the authorizer.
func (s *Service) audit(ctx context.Context, p *core.Principal, outcome, reason, awsRequestID string) {
	if s.auditor == nil {
		return
	}

	s.auditor.Record(ctx, core.AuditEvent{
		Time:           s.now(),
		RequestID:      core.RequestID(ctx),
		Principal:      p,
		Action:         core.ActionSearchQuery,
		Resource:       policyResource,
		Outcome:        outcome,
		Reason:         reason,
		AWSTarget:      s.roleARN,
		SourceIdentity: s.aws.SourceIdentity(p),
		AWSRequestID:   awsRequestID,
	})
}

// mapAWSError turns an InvokeWebSearch failure into the caller's error and a
// reason for the audit record. AWS messages are never passed on: a
// validation message could quote a merged domain filter.
func mapAWSError(err error) (*core.Error, string) {
	var (
		throttled   *types.ThrottlingException
		unavailable *types.ServiceUnavailableException
		internal    *types.InternalServerException
		invalid     *types.ValidationException
		denied      *types.AccessDeniedException
		notFound    *types.ResourceNotFoundException
	)

	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return core.Unavailable("search did not complete in time", time.Second, err), "timeout"
	case errors.As(err, &throttled):
		return core.Quota("web search is busy; retry later", time.Second), "aws_throttled"
	case errors.As(err, &unavailable):
		retry := time.Second
		if unavailable.RetryAfterSeconds != nil && *unavailable.RetryAfterSeconds > 0 {
			retry = time.Duration(*unavailable.RetryAfterSeconds) * time.Second
		}

		return core.Unavailable("web search is unavailable; retry later", retry, err), "aws_unavailable"
	case errors.As(err, &internal):
		return core.Unavailable("web search failed; retry later", time.Second, err), "aws_internal"
	case errors.As(err, &invalid):
		e := core.Invalid("the search service rejected the request; check the query, dates and country")
		e.Cause = err

		return e, "aws_validation"
	case errors.As(err, &denied):
		e := core.Forbidden()
		e.Cause = err

		return e, "aws_access_denied"
	case errors.As(err, &notFound):
		return core.Internal(fmt.Errorf("web search tool %s: %w", WebSearchID, err)), "aws_not_found"
	}

	var ce *core.Error
	if errors.As(err, &ce) {
		return ce, "error"
	}

	return core.Unavailable("web search failed; retry later", time.Second, err), "aws_error"
}

func requestIDOfError(err error) string {
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		return re.ServiceRequestID()
	}

	return ""
}

// query is a validated request.
type query struct {
	text       string
	maxResults int
	include    []string
	exclude    []string
	after      time.Time
	before     time.Time
	country    string
}

// validate checks the caller's request. Its messages quote only the caller's
// own input.
func validate(req Request) (query, error) {
	q := query{text: strings.TrimSpace(req.Query), maxResults: req.MaxResults}

	if q.text == "" {
		return q, core.Invalid("query is required")
	}

	if !utf8.ValidString(q.text) {
		return q, core.Invalid("query must be valid UTF-8")
	}

	if utf8.RuneCountInString(q.text) > MaxQueryLen {
		return q, core.Invalid("query is longer than %d characters", MaxQueryLen)
	}

	if q.maxResults == 0 {
		q.maxResults = DefaultMaxResults
	}

	if q.maxResults < 1 || q.maxResults > MaxMaxResults {
		return q, core.Invalid("max_results must be between 1 and %d", MaxMaxResults)
	}

	var err error

	q.include, err = callerDomains("include_domains", req.IncludeDomains)
	if err != nil {
		return q, err
	}

	q.exclude, err = callerDomains("exclude_domains", req.ExcludeDomains)
	if err != nil {
		return q, err
	}

	if !req.PublishedAfter.IsZero() {
		q.after = req.PublishedAfter.UTC()
	}

	if !req.PublishedBefore.IsZero() {
		q.before = req.PublishedBefore.UTC()
	}

	if !q.after.IsZero() && !q.before.IsZero() && q.after.After(q.before) {
		return q, core.Invalid("published_after is later than published_before")
	}

	if req.Country != "" {
		c := strings.ToUpper(strings.TrimSpace(req.Country))
		if len(c) != 2 || c[0] < 'A' || c[0] > 'Z' || c[1] < 'A' || c[1] > 'Z' {
			return q, core.Invalid("country must be an ISO 3166-1 alpha-2 code such as US")
		}

		q.country = c
	}

	return q, nil
}

func callerDomains(field string, in []string) ([]string, error) {
	if len(in) > MaxCallerDomains {
		return nil, core.Invalid("%s: at most %d domains", field, MaxCallerDomains)
	}

	out := make([]string, 0, len(in))

	for _, raw := range in {
		d, err := config.NormalizeDomain(raw)
		if err != nil {
			return nil, core.Invalid("%s: %v", field, err)
		}

		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}

	return out, nil
}
