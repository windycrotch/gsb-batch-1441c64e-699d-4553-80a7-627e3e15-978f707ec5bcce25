package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/zitadel/logging"

	"github.com/zitadel/saml/pkg/provider/models"
	"github.com/zitadel/saml/pkg/provider/xml/samlp"
)

// errAuthRequestAlreadyUsed is returned when a login callback asks for a
// request that already produced its assertion.
var errAuthRequestAlreadyUsed = errors.New("auth request already used")

func (p *IdentityProvider) callbackHandleFunc(w http.ResponseWriter, r *http.Request) {
	response := &Response{
		PostTemplate: p.postTemplate,
		ErrorFunc: func(err error) {
			http.Error(w, fmt.Errorf("failed to send response: %w", err).Error(), http.StatusInternalServerError)
		},
		Issuer: p.GetEntityID(r.Context()),
	}

	if err := r.ParseForm(); err != nil {
		logging.Error(err)
		http.Error(w, fmt.Errorf("failed to parse form: %w", err).Error(), http.StatusInternalServerError)
		return
	}

	requestID := r.Form.Get("id")
	if requestID == "" {
		err := fmt.Errorf("no requestID provided")
		logging.Error(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Keep the request the callback came for and the RelayState the caller
	// supplied, so that a failure response still correlates with the original
	// login attempt even when the request cannot be read from storage.
	response.RequestID = requestID
	response.RelayState = r.Form.Get("RelayState")

	authRequest, err := p.storage.AuthRequestByID(r.Context(), requestID)
	if err != nil {
		logging.Error(err)
		response.sendBackResponse(r, w, p.errorResponse(response, StatusCodeRequestDenied, fmt.Errorf("failed to get request: %w", err).Error()))
		return
	}
	response.RequestID = authRequest.GetAuthRequestID()
	response.RelayState = authRequest.GetRelayState()
	response.ProtocolBinding = authRequest.GetBindingType()
	response.AcsUrl = authRequest.GetAccessConsumerServiceURL()

	// Hold the request's gate before resolving the audience or issuing the
	// assertion. Concurrent callbacks for the same request queue here and only
	// one of them may issue an assertion; the others are answered with a
	// failure response because the request is already used.
	entry, ok := p.callbackGate().acquire(requestID)
	if !ok {
		logging.Error(errAuthRequestAlreadyUsed)
		response.sendBackResponse(r, w, p.errorResponse(response, StatusCodeRequestDenied, errAuthRequestAlreadyUsed.Error()))
		return
	}
	defer entry.release()

	entityID, err := p.storage.GetEntityIDByAppID(r.Context(), authRequest.GetApplicationID())
	if err != nil {
		logging.Error(err)
		response.sendBackResponse(r, w, p.errorResponse(response, StatusCodeResponder, fmt.Errorf("failed to get entityID: %w", err).Error()))
		return
	}
	response.Audience = entityID

	samlResponse, err := p.loginResponse(r.Context(), authRequest, response)
	if err != nil {
		response.sendBackResponse(r, w, response.makeFailedResponse(err.Error(), "failed to create response", p.TimeFormat))
		return
	}
	entry.markIssued()

	response.sendBackResponse(r, w, samlResponse)
	return
}

func (p *IdentityProvider) loginResponse(ctx context.Context, authRequest models.AuthRequestInt, response *Response) (*samlp.ResponseType, error) {
	if !authRequest.Done() {
		logging.Error(StatusCodeAuthNFailed)
		return nil, errors.New(StatusCodeAuthNFailed)
	}

	attrs := &Attributes{}
	if err := p.storage.SetUserinfoWithUserID(ctx, authRequest.GetApplicationID(), attrs, authRequest.GetUserID(), []int{}); err != nil {
		logging.Error(err)
		return nil, errors.New(StatusCodeInvalidAttrNameOrValue)
	}

	cert, key, err := getResponseCert(ctx, p.storage)
	if err != nil {
		logging.Error(err)
		return nil, errors.New(StatusCodeInvalidAttrNameOrValue)
	}

	samlResponse := response.makeSuccessfulResponse(attrs, p.TimeFormat, p.Expiration)
	if err := createSignature(response, samlResponse, key, cert, p.conf.SignatureAlgorithm); err != nil {
		logging.Error(err)
		return nil, errors.New(StatusCodeResponder)
	}
	return samlResponse, nil
}

func (p *IdentityProvider) errorResponse(response *Response, reason string, description string) *samlp.ResponseType {
	return response.makeFailedResponse(reason, description, p.TimeFormat)
}
