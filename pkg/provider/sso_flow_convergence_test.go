package provider

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	dsig "github.com/russellhaering/goxmldsig"

	"github.com/zitadel/saml/pkg/provider/key"
	"github.com/zitadel/saml/pkg/provider/models"
	"github.com/zitadel/saml/pkg/provider/serviceprovider"
	"github.com/zitadel/saml/pkg/provider/xml"
	"github.com/zitadel/saml/pkg/provider/xml/samlp"
)

const ctSPEntityID = "http://localhost:8000/saml/metadata"

const ctSPMetadata = `<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="` + ctSPEntityID + `">
  <SPSSODescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol" AuthnRequestsSigned="false" WantAssertionsSigned="false">
    <SingleLogoutService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="http://localhost:8000/saml/slo"></SingleLogoutService>
    <AssertionConsumerService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="https://sp.example.com/acs" index="1"></AssertionConsumerService>
  </SPSSODescriptor>
</EntityDescriptor>`

var (
	ctSAMLResponseValue = regexp.MustCompile(`(?s)name="SAMLResponse"\s*value="([^"]*)"`)
	ctRelayStateValue   = regexp.MustCompile(`(?s)name="RelayState"\s*value="([^"]*)"`)
)

type ctAuthRequest struct {
	id            string
	appID         string
	relayState    string
	acsURL        string
	binding       string
	authRequestID string
	issuer        string
	destination   string
	userID        string
	done          bool
}

func (a *ctAuthRequest) GetID() string                       { return a.id }
func (a *ctAuthRequest) GetApplicationID() string            { return a.appID }
func (a *ctAuthRequest) GetRelayState() string               { return a.relayState }
func (a *ctAuthRequest) GetAccessConsumerServiceURL() string { return a.acsURL }
func (a *ctAuthRequest) GetBindingType() string              { return a.binding }
func (a *ctAuthRequest) GetAuthRequestID() string            { return a.authRequestID }
func (a *ctAuthRequest) GetIssuer() string                   { return a.issuer }
func (a *ctAuthRequest) GetDestination() string              { return a.destination }
func (a *ctAuthRequest) GetUserID() string                   { return a.userID }
func (a *ctAuthRequest) Done() bool                          { return a.done }

// ctStorage is a concurrency-safe fake identity provider storage used by the
// SSO/callback convergence tests.
type ctStorage struct {
	mu sync.Mutex

	created   int
	createErr error

	authRequest models.AuthRequestInt

	byIDRequest models.AuthRequestInt
	byIDErr     error

	serviceProvider *serviceprovider.ServiceProvider
	entityID        string

	cert []byte
	pkey *rsa.PrivateKey
}

func (s *ctStorage) GetCA(context.Context) (*key.CertificateAndKey, error) { return nil, nil }

func (s *ctStorage) GetMetadataSigningKey(context.Context) (*key.CertificateAndKey, error) {
	return &key.CertificateAndKey{Certificate: s.cert, Key: s.pkey}, nil
}

func (s *ctStorage) GetResponseSigningKey(context.Context) (*key.CertificateAndKey, error) {
	return &key.CertificateAndKey{Certificate: s.cert, Key: s.pkey}, nil
}

func (s *ctStorage) GetEntityByID(context.Context, string) (*serviceprovider.ServiceProvider, error) {
	return s.serviceProvider, nil
}

func (s *ctStorage) GetEntityIDByAppID(context.Context, string) (string, error) {
	return s.entityID, nil
}

func (s *ctStorage) CreateAuthRequest(context.Context, *samlp.AuthnRequestType, string, string, string, string) (models.AuthRequestInt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.created++
	if s.createErr != nil {
		return nil, s.createErr
	}
	return s.authRequest, nil
}

func (s *ctStorage) AuthRequestByID(context.Context, string) (models.AuthRequestInt, error) {
	if s.byIDErr != nil {
		return nil, s.byIDErr
	}
	return s.byIDRequest, nil
}

func (s *ctStorage) SetUserinfoWithUserID(context.Context, string, models.AttributeSetter, string, []int) error {
	return nil
}

func (s *ctStorage) SetUserinfoWithLoginName(context.Context, models.AttributeSetter, string, []int) error {
	return nil
}

func (s *ctStorage) Health(context.Context) error { return nil }

func (s *ctStorage) createdCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.created
}

func (s *ctStorage) setCreateErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.createErr = err
}

func ctNewSigningCert(t *testing.T) ([]byte, *rsa.PrivateKey) {
	t.Helper()

	pkey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate rsa key: %v", err)
	}

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "zitadel-saml-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &pkey.PublicKey, pkey)
	if err != nil {
		t.Fatalf("failed to create certificate: %v", err)
	}
	return der, pkey
}

func ctNewStorage(t *testing.T, cert []byte, pkey *rsa.PrivateKey) *ctStorage {
	t.Helper()

	sp, err := serviceprovider.NewServiceProvider("sp-id", &serviceprovider.Config{
		Metadata: []byte(ctSPMetadata),
	}, func(id string) string {
		return "/login?id=" + url.QueryEscape(id)
	})
	if err != nil {
		t.Fatalf("failed to create service provider: %v", err)
	}

	return &ctStorage{
		serviceProvider: sp,
		entityID:        ctSPEntityID,
		cert:            cert,
		pkey:            pkey,
	}
}

func ctNewIdentityProvider(t *testing.T, storage IDPStorage) *IdentityProvider {
	t.Helper()

	idp, err := NewIdentityProvider(NewEndpoint("/saml/metadata"), &IdentityProviderConfig{
		SignatureAlgorithm: dsig.RSASHA256SignatureMethod,
		MetadataIDPConfig:  &MetadataIDPConfig{},
		Endpoints: &EndpointConfig{
			Callback:     ctEndpointPointer("/saml/login", "http://localhost:50002/saml/login"),
			SingleSignOn: ctEndpointPointer("/saml/SSO", "http://localhost:50002/saml/SSO"),
		},
	}, storage)
	if err != nil {
		t.Fatalf("failed to create identity provider: %v", err)
	}
	return idp
}

func ctEndpointPointer(path, endpointURL string) *Endpoint {
	endpoint := NewEndpointWithURL(path, endpointURL)
	return &endpoint
}

func ctCallWithIssuer(issuer string, w http.ResponseWriter, r *http.Request, handlerFunc http.HandlerFunc) {
	issuerFromRequest, _ := StaticIssuer(issuer)(true)
	interceptor := NewIssuerInterceptor(issuerFromRequest)
	interceptor.HandlerFunc(handlerFunc)(w, r)
}

func ctEncodeAuthnRequest(t *testing.T, id string) string {
	t.Helper()

	requestXML := fmt.Sprintf(`<samlp:AuthnRequest xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" ID="%s" Version="2.0" IssueInstant="2024-01-01T00:00:00.000Z" ProtocolBinding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST"><saml:Issuer Format="urn:oasis:names:tc:SAML:2.0:nameid-format:entity">%s</saml:Issuer><samlp:NameIDPolicy Format="urn:oasis:names:tc:SAML:2.0:nameid-format:transient" AllowCreate="true"/></samlp:AuthnRequest>`, id, ctSPEntityID)

	encoded, err := xml.DeflateAndBase64([]byte(requestXML))
	if err != nil {
		t.Fatalf("failed to encode authn request: %v", err)
	}
	return string(encoded)
}

func ctNewSSORequest(t *testing.T, idp *IdentityProvider, samlRequestID string) *http.Request {
	t.Helper()

	return httptest.NewRequest(
		http.MethodGet,
		idp.endpoints.singleSignOnEndpoint.Relative()+"?SAMLRequest="+url.QueryEscape(ctEncodeAuthnRequest(t, samlRequestID)),
		nil,
	)
}

func ctNewCallbackRequest(idp *IdentityProvider, requestID, relayState string) *http.Request {
	target := idp.endpoints.callbackEndpoint.Relative() + "?id=" + url.QueryEscape(requestID)
	if relayState != "" {
		target += "&RelayState=" + url.QueryEscape(relayState)
	}
	return httptest.NewRequest(http.MethodGet, target, nil)
}

// ctDecodePostResponse extracts and decodes the SAMLResponse of a POST-binding
// response page.
func ctDecodePostResponse(t *testing.T, body []byte) *samlp.ResponseType {
	t.Helper()

	matches := ctSAMLResponseValue.FindSubmatch(body)
	if len(matches) != 2 {
		t.Fatalf("no SAMLResponse found in response body: %s", body)
	}
	resp, err := xml.DecodeResponse("", true, html.UnescapeString(string(matches[1])))
	if err != nil {
		t.Fatalf("failed to decode SAMLResponse: %v", err)
	}
	return resp
}

func ctRelayStateOf(t *testing.T, body []byte) string {
	t.Helper()

	matches := ctRelayStateValue.FindSubmatch(body)
	if len(matches) != 2 {
		return ""
	}
	return html.UnescapeString(string(matches[1]))
}

func TestSSOFlow_DuplicateDeliveryReusesPersistedRequest(t *testing.T) {
	cert, pkey := ctNewSigningCert(t)
	storage := ctNewStorage(t, cert, pkey)
	storage.authRequest = &ctAuthRequest{
		id:            "login-id",
		appID:         "sp-id",
		relayState:    "relay",
		acsURL:        "https://sp.example.com/acs",
		binding:       PostBinding,
		authRequestID: "saml-id",
		done:          true,
	}
	idp := ctNewIdentityProvider(t, storage)

	samlRequestID := "duplicate-saml-id"
	locations := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		req := ctNewSSORequest(t, idp, samlRequestID)
		ctCallWithIssuer("http://localhost:50002", w, req, idp.ssoHandleFunc)

		res := w.Result()
		_ = res.Body.Close()
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("delivery %d: status = %d, want %d", i, res.StatusCode, http.StatusSeeOther)
		}
		locations = append(locations, res.Header.Get("Location"))
	}

	if got := storage.createdCount(); got != 1 {
		t.Errorf("CreateAuthRequest called %d times, want 1", got)
	}
	if locations[0] != locations[1] {
		t.Errorf("duplicate deliveries redirected to different login urls: %q / %q", locations[0], locations[1])
	}
	if !strings.Contains(locations[0], "login-id") {
		t.Errorf("redirect does not carry the persisted request id: %q", locations[0])
	}
}

func TestSSOFlow_ConcurrentDuplicateDeliveryPersistsOnce(t *testing.T) {
	cert, pkey := ctNewSigningCert(t)
	storage := ctNewStorage(t, cert, pkey)
	storage.authRequest = &ctAuthRequest{
		id:            "login-id",
		appID:         "sp-id",
		acsURL:        "https://sp.example.com/acs",
		binding:       PostBinding,
		authRequestID: "saml-id",
		done:          true,
	}
	idp := ctNewIdentityProvider(t, storage)

	const deliveries = 8
	var wg sync.WaitGroup
	wg.Add(deliveries)
	statuses := make([]int, deliveries)
	for i := 0; i < deliveries; i++ {
		go func(i int) {
			defer wg.Done()
			w := httptest.NewRecorder()
			req := ctNewSSORequest(t, idp, "shared-saml-id")
			ctCallWithIssuer("http://localhost:50002", w, req, idp.ssoHandleFunc)
			statuses[i] = w.Code
		}(i)
	}
	wg.Wait()

	for i, status := range statuses {
		if status != http.StatusSeeOther {
			t.Errorf("delivery %d: status = %d, want %d", i, status, http.StatusSeeOther)
		}
	}
	if got := storage.createdCount(); got != 1 {
		t.Errorf("CreateAuthRequest called %d times, want 1", got)
	}
}

func TestSSOFlow_StorageFailureReturnsFailureWithoutLoginRedirect(t *testing.T) {
	cert, pkey := ctNewSigningCert(t)
	storage := ctNewStorage(t, cert, pkey)
	storage.authRequest = &ctAuthRequest{
		id:            "login-id",
		appID:         "sp-id",
		acsURL:        "https://sp.example.com/acs",
		binding:       PostBinding,
		authRequestID: "saml-id",
		done:          true,
	}
	storage.setCreateErr(fmt.Errorf("storage unavailable"))
	idp := ctNewIdentityProvider(t, storage)

	w := httptest.NewRecorder()
	req := ctNewSSORequest(t, idp, "failing-saml-id")
	ctCallWithIssuer("http://localhost:50002", w, req, idp.ssoHandleFunc)

	res := w.Result()
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode == http.StatusSeeOther {
		t.Fatalf("storage failure redirected to the login page: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if location := res.Header.Get("Location"); strings.Contains(location, "/login") {
		t.Errorf("storage failure redirected to the login page: %q", location)
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	resp := ctDecodePostResponse(t, body)
	if resp.Status.StatusCode.Value != StatusCodeResponder {
		t.Errorf("failure status = %q, want %q", resp.Status.StatusCode.Value, StatusCodeResponder)
	}
	if resp.InResponseTo != "failing-saml-id" {
		t.Errorf("failure InResponseTo = %q, want %q", resp.InResponseTo, "failing-saml-id")
	}
}

func TestSSOFlow_StorageFailureThenRetryRecovers(t *testing.T) {
	cert, pkey := ctNewSigningCert(t)
	storage := ctNewStorage(t, cert, pkey)
	storage.authRequest = &ctAuthRequest{
		id:            "login-id",
		appID:         "sp-id",
		acsURL:        "https://sp.example.com/acs",
		binding:       PostBinding,
		authRequestID: "saml-id",
		done:          true,
	}
	storage.setCreateErr(fmt.Errorf("storage unavailable"))
	idp := ctNewIdentityProvider(t, storage)

	// First delivery fails and must not be remembered as a pending request.
	w := httptest.NewRecorder()
	ctCallWithIssuer("http://localhost:50002", w, ctNewSSORequest(t, idp, "retry-saml-id"), idp.ssoHandleFunc)
	first := w.Result()
	_ = first.Body.Close()
	if first.StatusCode == http.StatusSeeOther {
		t.Fatalf("storage failure redirected to the login page")
	}

	// Once storage recovers the same request can be persisted and the user is
	// sent to the login page.
	storage.setCreateErr(nil)
	w = httptest.NewRecorder()
	ctCallWithIssuer("http://localhost:50002", w, ctNewSSORequest(t, idp, "retry-saml-id"), idp.ssoHandleFunc)
	second := w.Result()
	_ = second.Body.Close()
	if second.StatusCode != http.StatusSeeOther {
		t.Errorf("retry after storage recovery: status = %d, want %d", second.StatusCode, http.StatusSeeOther)
	}
	if got := storage.createdCount(); got != 2 {
		t.Errorf("CreateAuthRequest called %d times, want 2 (failed attempt + successful retry)", got)
	}
}

func TestCallbackFlow_UnknownRequestReturnsFailureResponse(t *testing.T) {
	cert, pkey := ctNewSigningCert(t)
	storage := ctNewStorage(t, cert, pkey)
	storage.byIDErr = fmt.Errorf("request not found")
	idp := ctNewIdentityProvider(t, storage)

	w := httptest.NewRecorder()
	req := ctNewCallbackRequest(idp, "unknown-request-id", "relay")
	ctCallWithIssuer("http://localhost:50002", w, req, idp.callbackHandleFunc)

	res := w.Result()
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		t.Fatalf("unknown request: status = %d, want %d (a SAML failure response, not an HTTP error)", res.StatusCode, http.StatusOK)
	}

	body, err := ctReadAll(res.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	resp, err := xml.DecodeResponse("", false, string(body))
	if err != nil {
		t.Fatalf("failed to decode failure response: %v", err)
	}
	if resp.Status.StatusCode.Value != StatusCodeRequestDenied {
		t.Errorf("status = %q, want %q", resp.Status.StatusCode.Value, StatusCodeRequestDenied)
	}
	if resp.InResponseTo != "unknown-request-id" {
		t.Errorf("InResponseTo = %q, want %q", resp.InResponseTo, "unknown-request-id")
	}
}

func TestCallbackFlow_ConcurrentCallbacksIssueExactlyOneAssertion(t *testing.T) {
	cert, pkey := ctNewSigningCert(t)
	storage := ctNewStorage(t, cert, pkey)
	storage.byIDRequest = &ctAuthRequest{
		id:            "login-id",
		appID:         "sp-id",
		relayState:    "relay-state",
		acsURL:        "https://sp.example.com/acs",
		binding:       PostBinding,
		authRequestID: "saml-request-id",
		done:          true,
	}
	idp := ctNewIdentityProvider(t, storage)

	const callbacks = 8
	var wg sync.WaitGroup
	wg.Add(callbacks)
	statuses := make([]string, callbacks)
	codes := make([]int, callbacks)
	bodies := make([][]byte, callbacks)
	for i := 0; i < callbacks; i++ {
		go func(i int) {
			defer wg.Done()
			w := httptest.NewRecorder()
			req := ctNewCallbackRequest(idp, "login-id", "relay-state")
			ctCallWithIssuer("http://localhost:50002", w, req, idp.callbackHandleFunc)
			codes[i] = w.Code
			res := w.Result()
			defer func() { _ = res.Body.Close() }()
			body, _ := ctReadAll(res.Body)
			bodies[i] = append([]byte(nil), body...)
			if len(body) > 0 {
				if resp := ctDecodePostResponse(t, body); resp != nil {
					statuses[i] = resp.Status.StatusCode.Value
				}
			}
		}(i)
	}
	wg.Wait()

	successes := 0
	failures := 0
	for i := range statuses {
		if codes[i] != http.StatusOK {
			t.Errorf("callback %d: status = %d, want %d", i, codes[i], http.StatusOK)
			continue
		}
		switch statuses[i] {
		case StatusCodeSuccess:
			successes++
		case StatusCodeRequestDenied:
			failures++
			// A losing callback still correlates its failure with the request
			// and keeps the original relay state.
			resp := ctDecodePostResponse(t, bodies[i])
			if resp.InResponseTo != "saml-request-id" {
				t.Errorf("callback %d: failure InResponseTo = %q, want %q", i, resp.InResponseTo, "saml-request-id")
			}
			if got := ctRelayStateOf(t, bodies[i]); got != "relay-state" {
				t.Errorf("callback %d: failure RelayState = %q, want %q", i, got, "relay-state")
			}
		default:
			t.Errorf("callback %d: unexpected status %q", i, statuses[i])
		}
	}

	if successes != 1 {
		t.Errorf("successful callbacks = %d, want exactly 1", successes)
	}
	if failures != callbacks-1 {
		t.Errorf("failed callbacks = %d, want %d", failures, callbacks-1)
	}
}

func TestCallbackFlow_SequentialRepeatCallbackFails(t *testing.T) {
	cert, pkey := ctNewSigningCert(t)
	storage := ctNewStorage(t, cert, pkey)
	storage.byIDRequest = &ctAuthRequest{
		id:            "login-id",
		appID:         "sp-id",
		relayState:    "relay-state",
		acsURL:        "https://sp.example.com/acs",
		binding:       PostBinding,
		authRequestID: "saml-request-id",
		done:          true,
	}
	idp := ctNewIdentityProvider(t, storage)

	w := httptest.NewRecorder()
	ctCallWithIssuer("http://localhost:50002", w, ctNewCallbackRequest(idp, "login-id", "relay-state"), idp.callbackHandleFunc)
	first := w.Result()
	defer func() { _ = first.Body.Close() }()
	fbody, _ := ctReadAll(first.Body)
	if resp := ctDecodePostResponse(t, fbody); resp.Status.StatusCode.Value != StatusCodeSuccess {
		t.Fatalf("first callback status = %q, want %q", resp.Status.StatusCode.Value, StatusCodeSuccess)
	}

	w = httptest.NewRecorder()
	ctCallWithIssuer("http://localhost:50002", w, ctNewCallbackRequest(idp, "login-id", "relay-state"), idp.callbackHandleFunc)
	second := w.Result()
	defer func() { _ = second.Body.Close() }()
	sbody, _ := ctReadAll(second.Body)
	resp := ctDecodePostResponse(t, sbody)
	if resp.Status.StatusCode.Value != StatusCodeRequestDenied {
		t.Errorf("second callback status = %q, want %q", resp.Status.StatusCode.Value, StatusCodeRequestDenied)
	}
}

func TestCallbackFlow_SuccessfulAssertionCarriesAudienceRecipientAndRequest(t *testing.T) {
	cert, pkey := ctNewSigningCert(t)
	storage := ctNewStorage(t, cert, pkey)
	storage.byIDRequest = &ctAuthRequest{
		id:            "login-id",
		appID:         "sp-id",
		relayState:    "relay-state",
		acsURL:        "https://sp.example.com/acs",
		binding:       PostBinding,
		authRequestID: "saml-request-id",
		done:          true,
	}
	idp := ctNewIdentityProvider(t, storage)

	w := httptest.NewRecorder()
	ctCallWithIssuer("http://localhost:50002", w, ctNewCallbackRequest(idp, "login-id", "relay-state"), idp.callbackHandleFunc)
	res := w.Result()
	defer func() { _ = res.Body.Close() }()
	body, _ := ctReadAll(res.Body)

	resp := ctDecodePostResponse(t, body)
	if resp.Status.StatusCode.Value != StatusCodeSuccess {
		t.Fatalf("status = %q, want %q", resp.Status.StatusCode.Value, StatusCodeSuccess)
	}
	if resp.InResponseTo != "saml-request-id" {
		t.Errorf("Response.InResponseTo = %q, want %q", resp.InResponseTo, "saml-request-id")
	}
	if resp.Destination != "https://sp.example.com/acs" {
		t.Errorf("Response.Destination = %q, want %q", resp.Destination, "https://sp.example.com/acs")
	}

	assertion := resp.Assertion
	if len(assertion.Conditions.AudienceRestriction) == 0 || len(assertion.Conditions.AudienceRestriction[0].Audience) == 0 {
		t.Fatalf("assertion has no audience restriction")
	}
	if got := assertion.Conditions.AudienceRestriction[0].Audience[0]; got != ctSPEntityID {
		t.Errorf("audience = %q, want %q", got, ctSPEntityID)
	}
	if assertion.Subject == nil || len(assertion.Subject.SubjectConfirmation) == 0 || assertion.Subject.SubjectConfirmation[0].SubjectConfirmationData == nil {
		t.Fatalf("assertion has no subject confirmation data")
	}
	scd := assertion.Subject.SubjectConfirmation[0].SubjectConfirmationData
	if scd.Recipient != "https://sp.example.com/acs" {
		t.Errorf("recipient = %q, want %q", scd.Recipient, "https://sp.example.com/acs")
	}
	if scd.InResponseTo != "saml-request-id" {
		t.Errorf("SubjectConfirmationData.InResponseTo = %q, want %q", scd.InResponseTo, "saml-request-id")
	}
	if got := ctRelayStateOf(t, body); got != "relay-state" {
		t.Errorf("RelayState = %q, want %q", got, "relay-state")
	}
}

func ctReadAll(r io.Reader) ([]byte, error) {
	return io.ReadAll(r)
}
