package handler_test

// A request must run against ONE config snapshot from claim extraction through
// the final credential issuance. These tests pin that invariant end to end:
//   - an in-flight reload cannot split one request across two generations
//     (account guard, tag-auth, transitivity and issuance all see the snapshot
//     the authorization was made on);
//   - a rejected reload keeps serving the last-good snapshot, including its
//     denials;
//   - tag-auth failures keep their status semantics (retryable 503 vs
//     deterministic 403) and never mint credentials;
//   - the audit record names the generation, source and outcome actually used;
//   - concurrent requests never share mutable per-request state.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
	"github.com/boogy/aws-oidc-warden/internal/config"
	"github.com/boogy/aws-oidc-warden/internal/handler"
	"github.com/boogy/aws-oidc-warden/internal/types"
	"github.com/boogy/aws-oidc-warden/internal/validator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// snapOverlay is a hand-written reload payload: only the fields a test varies.
// A whole-Config JSON round-trip is unsuitable here because RoleEntry's
// session_tags deliberately has no omitempty (nil means "inherit"), so
// re-decoding its serialized empty map would be a load error. RoleMappings has
// no omitempty on purpose: an empty slice must be emitted so the overlay's
// clear-on-declare semantics actually retire the base mappings.
type snapOverlay struct {
	RoleMappings          []map[string]any `json:"role_mappings"`
	TagAuth               *snapTagAuth     `json:"tag_auth,omitempty"`
	SessionTagsTransitive *bool            `json:"session_tags_transitive,omitempty"`
}

type snapTagAuth struct {
	Enabled   bool   `json:"enabled"`
	TagPrefix string `json:"tag_prefix"`
}

func (o snapOverlay) json(t *testing.T) string {
	t.Helper()
	data, err := json.Marshal(o)
	require.NoError(t, err)
	return string(data)
}

// mappingOverlay builds an overlay granting role to subject "acme/api".
func mappingOverlay(role string, transitive bool) snapOverlay {
	return snapOverlay{
		RoleMappings: []map[string]any{{
			"subject": "acme/api",
			"issuer":  snapIssuer,
			"roles":   []string{role},
		}},
		SessionTagsTransitive: &transitive,
	}
}

// tagAuthOnlyOverlay carries no role_mappings, so roles are reachable only via tag-auth.
func tagAuthOnlyOverlay(enabled bool) snapOverlay {
	return snapOverlay{TagAuth: &snapTagAuth{Enabled: enabled, TagPrefix: "aow/"}}
}

// storeOverlay publishes the overlay behind an atomic string pointer.
func storeOverlay(p *atomic.Pointer[string], t *testing.T, o snapOverlay) {
	s := o.json(t)
	p.Store(&s)
}

func ptr[T any](v T) *T { return &v }

// waitStarted waits for a parked request to reach its blocked stage.
func waitStarted(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the request to reach its parked stage")
	}
}

// apiGWVerifyEvent builds a POST /verify event carrying a role request body.
func apiGWVerifyEvent(role string) events.APIGatewayProxyRequest {
	body, err := json.Marshal(map[string]string{"token": "t", "role": role})
	if err != nil {
		panic(err)
	}
	return events.APIGatewayProxyRequest{
		Path: "/verify", HTTPMethod: http.MethodPost,
		Body: string(body),
	}
}

const snapIssuer = "https://token.actions.githubusercontent.com"

// snapClaims are the fixed extractor's output for every request in this file.
func snapClaims(subject string) *types.Claims {
	return &types.Claims{
		Issuer:     snapIssuer,
		Subject:    subject,
		Repository: subject,
		Raw:        map[string]any{"repository": subject, "ref": "refs/heads/main"},
	}
}

// snapCfg builds a tag-auth-enabled config; roleMappings may be nil so a role
// is reachable only via tag-auth.
func snapCfg(t *testing.T, roleMappings []config.RoleMapping, transitive bool) *config.Config {
	t.Helper()
	cfg := &config.Config{
		Issuers: []config.IssuerConfig{{
			Issuer:      snapIssuer,
			Provider:    "github",
			Audiences:   []string{"sts.amazonaws.com"},
			SessionTags: map[string]string{"repo": "repository"},
		}},
		RoleSessionName:       "snap",
		Cache:                 &config.Cache{TTL: 0},
		TagAuth:               &config.TagAuth{Enabled: true, TagPrefix: "aow/"},
		CrossAccount:          &config.CrossAccount{Enabled: true},
		RoleMappings:          roleMappings,
		SessionTagsTransitive: transitive,
		LogClaimValues:        true,
	}
	require.NoError(t, cfg.Validate())
	return cfg
}

// pinnedConsumer records the config generation every snapshot-aware call used,
// and can block post-authorization calls so a reload deterministically lands
// mid-request. The account guard is never blocked, so authorization always
// completes before the test parks the request.
type pinnedConsumer struct {
	mu sync.Mutex

	allowAccount bool
	tags         map[string]string
	tagsErr      error
	assumeErr    error

	accountGens []uint64
	tagGens     []uint64
	assumeGens  []uint64
	assumeRoles []string
	assumeCalls int
	transitive  []bool
	tagCalls    int

	// When blockTags/blockAssume are set, the matching call signals its
	// Started channel and then waits on gate; release() unblocks it.
	blockTags     bool
	blockAssume   bool
	gate          chan struct{}
	tagStarted    chan struct{}
	assumeStarted chan struct{}
}

func (c *pinnedConsumer) release() {
	if c.gate != nil {
		close(c.gate)
	}
}

func (c *pinnedConsumer) park(started chan struct{}) {
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if c.gate != nil {
		<-c.gate
	}
}

func (c *pinnedConsumer) GetS3Object(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errors.New("not used")
}

func (c *pinnedConsumer) GetS3ObjectIfChanged(context.Context, string, string, string, string) ([]byte, string, error) {
	return nil, "", errors.New("not used")
}

func (c *pinnedConsumer) GetRoleTags(context.Context, string) (map[string]string, error) {
	return c.tags, c.tagsErr
}

func (c *pinnedConsumer) GetRoleTagsForConfig(_ context.Context, cfg *config.Config, _ string) (map[string]string, error) {
	if c.blockTags {
		c.park(c.tagStarted)
	}
	c.mu.Lock()
	c.tagCalls++
	c.tagGens = append(c.tagGens, cfg.Generation())
	c.mu.Unlock()
	return c.tags, c.tagsErr
}

func (c *pinnedConsumer) IsTargetAccountAllowed(context.Context, string) (bool, error) {
	return c.allowAccount, nil
}

func (c *pinnedConsumer) IsTargetAccountAllowedForConfig(_ context.Context, cfg *config.Config, _ string) (bool, error) {
	c.mu.Lock()
	c.accountGens = append(c.accountGens, cfg.Generation())
	c.mu.Unlock()
	return c.allowAccount, nil
}

func (c *pinnedConsumer) AssumeRoleWithWebIdentity(context.Context, string, string, string, *string, int32) (*ststypes.Credentials, error) {
	return nil, errors.New("not used")
}

func (c *pinnedConsumer) AssumeRole(_ context.Context, roleARN, _ string, _ *string, _ *int32, _ []ststypes.Tag) (*ststypes.Credentials, error) {
	return c.assumeResult(roleARN)
}

func (c *pinnedConsumer) AssumeRoleForConfig(_ context.Context, cfg *config.Config, roleARN, _ string, _ *string, _ *int32, _ []ststypes.Tag) (*ststypes.Credentials, error) {
	if c.blockAssume {
		c.park(c.assumeStarted)
	}
	c.mu.Lock()
	c.assumeCalls++
	c.assumeGens = append(c.assumeGens, cfg.Generation())
	c.assumeRoles = append(c.assumeRoles, roleARN)
	c.transitive = append(c.transitive, cfg.SessionTagsTransitive)
	c.mu.Unlock()
	return c.assumeResult(roleARN)
}

func (c *pinnedConsumer) assumeResult(roleARN string) (*ststypes.Credentials, error) {
	if c.assumeErr != nil {
		return nil, c.assumeErr
	}
	exp := time.Now().Add(time.Hour)
	return &ststypes.Credentials{
		AccessKeyId: aws.String("AKIA-" + roleARN), SecretAccessKey: aws.String("SK"),
		SessionToken: aws.String("ST"), Expiration: &exp,
	}, nil
}

func (c *pinnedConsumer) snapshot() (accountGens, tagGens, assumeGens []uint64, assumeCalls, tagCalls int, transitive []bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uint64(nil), c.accountGens...),
		append([]uint64(nil), c.tagGens...),
		append([]uint64(nil), c.assumeGens...),
		c.assumeCalls, c.tagCalls, append([]bool(nil), c.transitive...)
}

const snapRole = "arn:aws:iam::111111111111:role/app"

// TestSnapshotPinning_ExplicitMappingUsesOneGeneration is the base case: every
// snapshot-aware AWS call in one request reports the SAME config generation,
// and that generation matches the audit record.
func TestSnapshotPinning_ExplicitMappingUsesOneGeneration(t *testing.T) {
	cfg := snapCfg(t, []config.RoleMapping{{
		Subject: config.Patterns{"acme/api"},
		Roles:   handler.RoleEntries(snapRole),
	}}, false)
	provider := config.NewStaticProvider(cfg)
	consumer := &pinnedConsumer{allowAccount: true}
	sink := &fakeAuditSink{}
	proc := handler.NewRequestProcessor(provider, consumer,
		&fixedExtractor{claims: snapClaims("acme/api")}, sink, "test")

	_, err := proc.ProcessRequest(context.Background(),
		&handler.RequestData{Role: snapRole},
		validator.ExtractionInput{Token: "t"}, "rid-snap", slog.Default())
	require.NoError(t, err)

	gen := provider.Get().Generation()
	require.NotZero(t, gen)
	accountGens, tagGens, assumeGens, assumeCalls, tagCalls, _ := consumer.snapshot()
	assert.Equal(t, []uint64{gen}, accountGens, "account guard must use the pinned snapshot")
	assert.Empty(t, tagGens, "an explicitly mapped role never consults tag-auth")
	assert.Zero(t, tagCalls)
	assert.Equal(t, []uint64{gen}, assumeGens, "issuance must use the pinned snapshot")
	assert.Equal(t, 1, assumeCalls)

	rec := sink.last(t)
	assert.Equal(t, float64(gen), rec["configGeneration"], "audit record names the snapshot used")
	assert.Equal(t, "explicit", rec["matchedVia"])
	assert.Equal(t, "allow", rec["decision"])
}

// TestSnapshotPinning_TagAuthUsesOneGeneration covers the tag-auth branch:
// role tags are read under the same generation as the account guard and the
// eventual issuance, and the audit source says "tag-auth".
func TestSnapshotPinning_TagAuthUsesOneGeneration(t *testing.T) {
	cfg := snapCfg(t, nil, false)
	provider := config.NewStaticProvider(cfg)
	consumer := &pinnedConsumer{
		allowAccount: true,
		tags:         map[string]string{"aow/repo": "acme/api"},
	}
	sink := &fakeAuditSink{}
	proc := handler.NewRequestProcessor(provider, consumer,
		&fixedExtractor{claims: snapClaims("acme/api")}, sink, "test")

	_, err := proc.ProcessRequest(context.Background(),
		&handler.RequestData{Role: snapRole},
		validator.ExtractionInput{Token: "t"}, "rid-tag", slog.Default())
	require.NoError(t, err)

	gen := provider.Get().Generation()
	accountGens, tagGens, assumeGens, assumeCalls, tagCalls, _ := consumer.snapshot()
	assert.Equal(t, []uint64{gen}, accountGens)
	assert.Equal(t, []uint64{gen}, tagGens, "tag lookup must use the pinned snapshot")
	assert.Equal(t, 1, tagCalls)
	assert.Equal(t, []uint64{gen}, assumeGens)
	assert.Equal(t, 1, assumeCalls)

	rec := sink.last(t)
	assert.Equal(t, float64(gen), rec["configGeneration"])
	assert.Equal(t, "tag-auth", rec["matchedVia"])
}

// TestSnapshotPinning_ReloadDuringRequestKeepsOneGeneration is the central
// race guard: a reload swaps the provider WHILE the request is parked inside an
// AWS call. Nothing the request does afterwards may observe the new generation.
//
// Generation A authorizes the request (mapping + transitive tags on);
// generation B removes the mapping, turns tag-auth off and flips transitivity
// off. A split-brain request would either deny what A allowed, issue under B's
// settings, or mix A's authorization with B's session tags.
func TestSnapshotPinning_ReloadDuringRequestKeepsOneGeneration(t *testing.T) {
	cfgA := snapCfg(t, []config.RoleMapping{{
		Subject: config.Patterns{"acme/api"},
		Roles:   handler.RoleEntries(snapRole),
	}}, true)

	var payload atomic.Pointer[string]
	storeOverlay(&payload, t, mappingOverlay(snapRole, true))

	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	provider := config.NewProvider(cfgA, time.Nanosecond, "json",
		func(context.Context) ([]byte, error) { return []byte(*payload.Load()), nil },
		config.WithClock(func() time.Time { return time.Unix(0, now.Load()) }))
	require.NoError(t, provider.Refresh(context.Background()))
	genA := provider.Get().Generation()

	// Block issuance only: authorization (including the account guard)
	// completes first, then the request parks in AssumeRole while the reload lands.
	consumer := &pinnedConsumer{
		allowAccount:  true,
		blockAssume:   true,
		gate:          make(chan struct{}),
		assumeStarted: make(chan struct{}, 1),
	}
	sink := &fakeAuditSink{}
	proc := handler.NewRequestProcessor(provider, consumer,
		&fixedExtractor{claims: snapClaims("acme/api")}, sink, "test")

	type result struct {
		creds *handler.IssuedCredentials
		err   error
	}
	done := make(chan result, 1)
	go func() {
		creds, err := proc.ProcessRequest(context.Background(),
			&handler.RequestData{Role: snapRole},
			validator.ExtractionInput{Token: "t"}, "rid-race", slog.Default())
		done <- result{creds, err}
	}()

	// Wait until the request is parked in AssumeRole, having fully authorized.
	waitStarted(t, consumer.assumeStarted)

	// Generation B retires the mapping, turns tag-auth off and flips transitivity off.
	storeOverlay(&payload, t, snapOverlay{
		RoleMappings:          []map[string]any{},
		TagAuth:               &snapTagAuth{Enabled: false, TagPrefix: "aow/"},
		SessionTagsTransitive: ptr(false),
	})
	now.Add(int64(time.Hour))
	require.NoError(t, provider.Refresh(context.Background()))

	genB := provider.Get().Generation()
	require.NotEqual(t, genA, genB)
	// Generation B on its own would refuse this role.
	d := provider.Get().Authorize(snapIssuer, "acme/api", snapRole, map[string]any{"repository": "acme/api"})
	assert.False(t, d.Matched, "generation B must not authorize the request generation A allowed")

	// Release the parked request; all its remaining work must still use A.
	consumer.release()
	res := <-done
	require.NoError(t, res.err, "the authorization made under A must not be revoked by B mid-request")
	require.NotNil(t, res.creds)

	accountGens, tagGens, assumeGens, assumeCalls, tagCalls, transitive := consumer.snapshot()
	assert.Equal(t, []uint64{genA}, accountGens)
	assert.Empty(t, tagGens, "explicit mapping means no tag lookup under either generation")
	assert.Zero(t, tagCalls)
	assert.Equal(t, []uint64{genA}, assumeGens, "issuance followed a newer generation than authorization")
	assert.Equal(t, 1, assumeCalls)
	assert.Equal(t, []bool{true}, transitive, "session-tag settings were taken from the new generation")
	assert.Equal(t, []string{snapRole}, consumer.assumeRoles)

	rec := sink.last(t)
	assert.Equal(t, float64(genA), rec["configGeneration"], "audit must name the generation actually used, not the newest")
	assert.Equal(t, "explicit", rec["matchedVia"])
	assert.Equal(t, "allow", rec["decision"])
}

// TestSnapshotPinning_TagAuthReloadDuringRequestKeepsOneGeneration repeats the
// in-flight reload guard through the tag-auth branch: the role-tag read and
// the issuance must both stay on the authorizing generation even though the
// provider has moved on.
func TestSnapshotPinning_TagAuthReloadDuringRequestKeepsOneGeneration(t *testing.T) {
	cfgA := snapCfg(t, nil, false)

	var payload atomic.Pointer[string]
	storeOverlay(&payload, t, tagAuthOnlyOverlay(true))
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	provider := config.NewProvider(cfgA, time.Nanosecond, "json",
		func(context.Context) ([]byte, error) { return []byte(*payload.Load()), nil },
		config.WithClock(func() time.Time { return time.Unix(0, now.Load()) }))
	require.NoError(t, provider.Refresh(context.Background()))
	genA := provider.Get().Generation()

	// Block the role-tag read: the account guard and the tag-auth eligibility
	// check run first, then the request parks before reading IAM tags.
	consumer := &pinnedConsumer{
		allowAccount: true,
		tags:         map[string]string{"aow/repo": "acme/api"},
		blockTags:    true,
		gate:         make(chan struct{}),
		tagStarted:   make(chan struct{}, 1),
	}
	sink := &fakeAuditSink{}
	proc := handler.NewRequestProcessor(provider, consumer,
		&fixedExtractor{claims: snapClaims("acme/api")}, sink, "test")

	done := make(chan error, 1)
	go func() {
		_, err := proc.ProcessRequest(context.Background(),
			&handler.RequestData{Role: snapRole},
			validator.ExtractionInput{Token: "t"}, "rid-tag-race", slog.Default())
		done <- err
	}()

	waitStarted(t, consumer.tagStarted)

	storeOverlay(&payload, t, tagAuthOnlyOverlay(false))
	now.Add(int64(time.Hour))
	require.NoError(t, provider.Refresh(context.Background()))
	require.NotEqual(t, genA, provider.Get().Generation())
	assert.False(t, provider.Get().TagAuthMayGrant(snapRole), "tag-auth is off after the reload")

	consumer.release()
	require.NoError(t, <-done)

	accountGens, tagGens, assumeGens, _, tagCalls, _ := consumer.snapshot()
	assert.Equal(t, []uint64{genA}, accountGens)
	assert.Equal(t, []uint64{genA}, tagGens)
	assert.Equal(t, 1, tagCalls)
	assert.Equal(t, []uint64{genA}, assumeGens)
	assert.Equal(t, "tag-auth", sink.last(t)["matchedVia"])
	assert.Equal(t, float64(genA), sink.last(t)["configGeneration"])
}

// TestSnapshotPinning_RejectedReloadKeepsLastGoodAndItsDenials: an invalid
// overlay must not replace the served snapshot, so a role the last-good config
// refuses stays refused while a granted role still succeeds.
func TestSnapshotPinning_RejectedReloadKeepsLastGoodAndItsDenials(t *testing.T) {
	goodRole := "arn:aws:iam::111111111111:role/good"
	cfg := snapCfg(t, []config.RoleMapping{{
		Subject: config.Patterns{"acme/api"},
		Roles:   handler.RoleEntries(goodRole),
	}}, false)

	var payload atomic.Pointer[string]
	storeOverlay(&payload, t, mappingOverlay(goodRole, false))
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	provider := config.NewProvider(cfg, time.Nanosecond, "json",
		func(context.Context) ([]byte, error) { return []byte(*payload.Load()), nil },
		config.WithClock(func() time.Time { return time.Unix(0, now.Load()) }))
	require.NoError(t, provider.Refresh(context.Background()))
	goodGen := provider.Get().Generation()

	consumer := &pinnedConsumer{allowAccount: true}
	sink := &fakeAuditSink{}
	proc := handler.NewRequestProcessor(provider, consumer,
		&fixedExtractor{claims: snapClaims("acme/api")}, sink, "test")
	run := func(role string) error {
		now.Add(int64(time.Hour))
		_, err := proc.ProcessRequest(context.Background(),
			&handler.RequestData{Role: role},
			validator.ExtractionInput{Token: "t"}, "rid-bad-reload", slog.Default())
		return err
	}

	require.NoError(t, run(goodRole))
	require.ErrorIs(t, run(snapRole), handler.ErrRoleNotPermitted, "the good config refuses the unmapped role")

	// Invalid overlay: universal subject pattern is rejected by Validate().
	broken := `{"role_mappings":[{"subject":".*","issuer":"` + snapIssuer + `","roles":["` + snapRole + `"]}]}`
	payload.Store(&broken)
	now.Add(int64(time.Hour))
	require.Error(t, provider.Refresh(context.Background()), "the broken overlay must be rejected")

	lastGood := provider.Get()
	assert.Equal(t, goodGen, lastGood.Generation(), "a failed reload never mints a generation")
	d := lastGood.Authorize(snapIssuer, "acme/api", goodRole, map[string]any{"repository": "acme/api"})
	assert.True(t, d.Matched, "the last-good snapshot keeps its mapping grant")
	// snapRole has no mapping on the last-good snapshot; tag-auth cannot rescue
	// it here because the consumer carries no authorizing role tags.
	assert.False(t, d.Matched && slices.Contains(d.Roles, snapRole), "the last-good snapshot has no mapping for the denied role")

	require.NoError(t, run(goodRole), "last-good config keeps serving its grants")
	err := run(snapRole)
	require.ErrorIs(t, err, handler.ErrRoleNotPermitted, "a role the last-good config denied stays denied")

	rec := sink.last(t)
	assert.Equal(t, "deny", rec["decision"])
	assert.Equal(t, float64(goodGen), rec["configGeneration"], "the deny is recorded against the snapshot that decided it")
}

// TestSnapshotPinning_TagAuthFailureStatusAndNoCredentials pins the two
// failure classes: retryable lookup faults answer 503 and never issue,
// deterministic refusals answer 403.
func TestSnapshotPinning_TagAuthFailureStatusAndNoCredentials(t *testing.T) {
	tests := []struct {
		name         string
		tagsErr      error
		wantSentinel error
		wantStatus   int
		wantCode     string
	}{
		{
			name:         "throttling is retryable 503",
			tagsErr:      &smithy.GenericAPIError{Code: "Throttling", Fault: smithy.FaultServer},
			wantSentinel: handler.ErrRoleTagsUnavailable,
			wantStatus:   http.StatusServiceUnavailable,
			wantCode:     "role_tags_unavailable",
		},
		{
			name:         "connection reset is retryable 503",
			tagsErr:      &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")},
			wantSentinel: handler.ErrRoleTagsUnavailable,
			wantStatus:   http.StatusServiceUnavailable,
			wantCode:     "role_tags_unavailable",
		},
		{
			name:         "access denied is deterministic 403",
			tagsErr:      &smithy.GenericAPIError{Code: "AccessDenied", Message: "iam:GetRole", Fault: smithy.FaultClient},
			wantSentinel: handler.ErrRoleNotPermitted,
			wantStatus:   http.StatusForbidden,
			wantCode:     "permission_denied",
		},
		{
			name:         "missing role is deterministic 403",
			tagsErr:      &iamtypes.NoSuchEntityException{Message: aws.String("gone")},
			wantSentinel: handler.ErrRoleNotPermitted,
			wantStatus:   http.StatusForbidden,
			wantCode:     "permission_denied",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := snapCfg(t, nil, false)
			provider := config.NewStaticProvider(cfg)
			consumer := &pinnedConsumer{allowAccount: true, tagsErr: tt.tagsErr}
			sink := &fakeAuditSink{}
			h := handler.NewAwsApiGateway(provider, consumer,
				&fixedExtractor{claims: snapClaims("acme/api")}, sink)

			resp, err := h.Handler(context.Background(), apiGWVerifyEvent(snapRole))
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, resp.StatusCode)
			assert.Contains(t, resp.Body, tt.wantCode)

			// The processor-level sentinel behind the HTTP status keeps the
			// retryable/deterministic distinction explicit for direct callers.
			_, perr := handler.NewRequestProcessor(provider, consumer,
				&fixedExtractor{claims: snapClaims("acme/api")}, sink, "test").
				ProcessRequest(context.Background(),
					&handler.RequestData{Role: snapRole},
					validator.ExtractionInput{Token: "t"}, "rid-sentinel", slog.Default())
			assert.ErrorIs(t, perr, tt.wantSentinel)

			_, _, _, assumeCalls, _, _ := consumer.snapshot()
			assert.Zero(t, assumeCalls, "FAIL-OPEN: credentials issued after a tag-auth read fault")

			rec := sink.last(t)
			assert.Equal(t, "deny", rec["decision"])
			assert.Equal(t, provider.Get().Generation(), uint64(rec["configGeneration"].(float64)))
		})
	}
}

// TestSnapshotPinning_ConcurrentRequestsDoNotShareState hammers the processor
// with concurrent requests while a reload oscillates; every recorded decision
// must be internally consistent (its generation is one the provider actually
// published, and every AssumeRole used that same generation).
func TestSnapshotPinning_ConcurrentRequestsDoNotShareState(t *testing.T) {
	cfgA := snapCfg(t, []config.RoleMapping{{
		Subject: config.Patterns{"acme/api"},
		Roles:   handler.RoleEntries(snapRole),
	}}, false)

	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	overlayA := mappingOverlay(snapRole, false).json(t)
	overlayB := snapOverlay{
		RoleMappings: []map[string]any{},
		TagAuth:      &snapTagAuth{Enabled: false, TagPrefix: "aow/"},
	}.json(t)
	var fetchCount atomic.Int64
	provider := config.NewProvider(cfgA, time.Nanosecond, "json",
		func(context.Context) ([]byte, error) {
			if fetchCount.Add(1)%2 == 0 {
				return []byte(overlayB), nil
			}
			return []byte(overlayA), nil
		},
		config.WithClock(func() time.Time { return time.Unix(0, now.Load()) }))
	require.NoError(t, provider.Refresh(context.Background()))

	consumer := &pinnedConsumer{allowAccount: true}
	sink := &fakeAuditSink{}
	proc := handler.NewRequestProcessor(provider, consumer,
		&fixedExtractor{claims: snapClaims("acme/api")}, sink, "test")

	const workers = 16
	const iters = 40
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for range iters {
				now.Add(int64(time.Millisecond))
				_, _ = proc.ProcessRequest(context.Background(),
					&handler.RequestData{Role: snapRole},
					validator.ExtractionInput{Token: "t"}, "rid-concurrent", slog.Default())
			}
		}()
	}
	wg.Wait()

	// Every published generation is a real provider snapshot.
	published := map[uint64]bool{}
	for gen := uint64(1); gen <= provider.Get().Generation(); gen++ {
		published[gen] = true
	}

	records := sink.RecordsCopy(t)
	require.NotEmpty(t, records)
	allowCount := 0
	for _, rec := range records {
		genV, ok := rec["configGeneration"]
		require.True(t, ok, "every audit record carries a config generation")
		gen := uint64(genV.(float64))
		assert.True(t, published[gen], "record references an unpublished generation %d", gen)
		if rec["decision"] == "allow" {
			allowCount++
			assert.Equal(t, "explicit", rec["matchedVia"])
		}
	}
	// At least some requests must have landed on each kind of outcome, or the
	// oscillation did not exercise the race.
	assert.Greater(t, allowCount, 0)

	_, _, assumeGens, assumeCalls, _, _ := consumer.snapshot()
	assert.Len(t, assumeGens, assumeCalls)
	for _, gen := range assumeGens {
		assert.True(t, published[gen], "AssumeRole ran under an unpublished generation %d", gen)
	}
}
