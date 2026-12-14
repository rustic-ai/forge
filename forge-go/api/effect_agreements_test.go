package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// agreementCall sends one request to an agreement handler, with the front
// end's identity headers when given.
func agreementCall(t *testing.T, handler http.HandlerFunc, method, target string, body interface{}, headers map[string]string, pathValues map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for k, v := range pathValues {
		req.SetPathValue(k, v)
	}
	rr := httptest.NewRecorder()
	handler(rr, req)
	return rr
}

func hostedHeaders(userID, role string) map[string]string {
	headers := map[string]string{effectiveUserHeader: userID, effectiveOrgHeader: testOrgID}
	if role != "" {
		headers[effectiveRoleHeader] = role
	}
	return headers
}

func browserProfileAgreement(scope string, effect registry.Effect) EffectAgreementRequest {
	return EffectAgreementRequest{Scope: scope, SourceKind: registry.EffectSourceImplementation, SourceID: testBrowserImpl,
		EffectID: effect.ID, DeclarationSHA256: effect.DeclarationSHA256()}
}

func TestLocalModeOneAgreementCoversEveryChat(t *testing.T) {
	env := newEffectsEnv(t, true, nil)
	env.srv.localUI = newLocalUIState(localIdentity{UserID: "local-user", UserName: "Me", OrganizationID: testOrgID, OrganizationName: "Mine"})
	env.srv.configurationError = nil

	rr := agreementCall(t, env.srv.handleRecordEffectAgreement(), http.MethodPost, "/api/effect-agreements",
		browserProfileAgreement("org", testBrowserEffects[1]), nil, nil)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	agreement := decodeJSON[store.DependencyEffectAgreement](t, rr)
	assert.Equal(t, store.EffectScopeOrg, agreement.Scope, "the local user is an organization admin")
	assert.Equal(t, "local-user", agreement.AgreedBy)
	assert.Empty(t, agreement.UserID)

	// Again: the active agreement, 200.
	rr = agreementCall(t, env.srv.handleRecordEffectAgreement(), http.MethodPost, "/api/effect-agreements",
		browserProfileAgreement("org", testBrowserEffects[1]), nil, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, agreement.ID, decodeJSON[store.DependencyEffectAgreement](t, rr).ID)

	for _, owner := range []string{"local-user", "another"} {
		response, err := env.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: owner})
		require.NoError(t, err)
		assert.Equal(t, "configured", findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectBrowserProfile).Status)
	}

	rr = agreementCall(t, env.srv.handleListEffectAgreements(), http.MethodGet,
		"/api/effect-agreements?source_kind=implementation&source_id="+testBrowserImpl, nil, nil, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	list := decodeJSON[EffectAgreementsResponse](t, rr)
	assert.True(t, list.CanManage)
	require.Len(t, list.Organization, 1)
	assert.Empty(t, list.Own)
}

func TestHostedAgreementsByRole(t *testing.T) {
	env := newEffectsEnv(t, false, nil)
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	record := env.srv.handleRecordEffectAgreement()
	hosted := testBrowserEffects[2]

	// scope org needs an organization admin, and the role header counts only
	// with FORGE_TRUST_ROLE_HEADER=1.
	rr := agreementCall(t, record, http.MethodPost, "/api/effect-agreements", browserProfileAgreement("org", hosted), hostedHeaders("user-a", roleOrgAdmin), nil)
	require.Equal(t, http.StatusForbidden, rr.Code, "role header without FORGE_TRUST_ROLE_HEADER")
	t.Setenv(trustRoleHeaderEnv, "1")
	rr = agreementCall(t, record, http.MethodPost, "/api/effect-agreements", browserProfileAgreement("org", hosted), hostedHeaders("user-a", ""), nil)
	require.Equal(t, http.StatusForbidden, rr.Code, "no role")
	// Without the identity headers, nothing.
	rr = agreementCall(t, record, http.MethodPost, "/api/effect-agreements", browserProfileAgreement("user", hosted), nil, nil)
	require.Equal(t, http.StatusForbidden, rr.Code)
	// Naming another organization is refused.
	other := browserProfileAgreement("user", hosted)
	other.OrgID = "org-2"
	rr = agreementCall(t, record, http.MethodPost, "/api/effect-agreements", other, hostedHeaders("user-a", ""), nil)
	require.Equal(t, http.StatusForbidden, rr.Code)

	// A user's own agreement covers their chats only.
	rr = agreementCall(t, record, http.MethodPost, "/api/effect-agreements", browserProfileAgreement("user", hosted), hostedHeaders("user-a", ""), nil)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	own := decodeJSON[store.DependencyEffectAgreement](t, rr)
	assert.Equal(t, "user-a", own.UserID)
	status := func(owner string) string {
		response, err := env.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: owner})
		require.NoError(t, err)
		return findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectBrowserProfile).Status
	}
	assert.Equal(t, "configured", status("user-a"))
	assert.Equal(t, "missing", status("user-b"))

	// Only a declaration the source makes now can be agreed, and only a
	// known kind.
	rr = agreementCall(t, record, http.MethodPost, "/api/effect-agreements",
		EffectAgreementRequest{Scope: "user", SourceKind: "implementation", SourceID: testBrowserImpl, EffectID: "browser-profile",
			DeclarationSHA256: registry.Effect{ID: "browser-profile", Summary: "Something else."}.DeclarationSHA256()}, hostedHeaders("user-a", ""), nil)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, "a declaration the source doesn't make is refused")
	rr = agreementCall(t, record, http.MethodPost, "/api/effect-agreements",
		EffectAgreementRequest{Scope: "user", SourceKind: "implementation", SourceID: testBrowserImpl, EffectID: "reads-files", DeclarationSHA256: "x"},
		hostedHeaders("user-a", ""), nil)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code)

	// An organization admin's agreement covers everyone, through any server.
	second := NewServer(env.db, nil, nil, nil, nil, ":0")
	rr = agreementCall(t, second.handleRecordEffectAgreement(), http.MethodPost, "/api/effect-agreements",
		browserProfileAgreement("org", hosted), hostedHeaders("admin", roleOrgAdmin), nil)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	orgAgreement := decodeJSON[store.DependencyEffectAgreement](t, rr)
	assert.Equal(t, "configured", status("user-b"))

	// GET: the organization's, the caller's own, can_manage.
	list := func(user, role string) EffectAgreementsResponse {
		rr := agreementCall(t, env.srv.handleListEffectAgreements(), http.MethodGet,
			"/api/effect-agreements?source_kind=implementation&source_id="+testBrowserImpl, nil, hostedHeaders(user, role), nil)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decodeJSON[EffectAgreementsResponse](t, rr)
	}
	a := list("user-a", "")
	assert.False(t, a.CanManage)
	assert.Len(t, a.Organization, 1)
	require.Len(t, a.Own, 1)
	assert.Equal(t, own.ID, a.Own[0].ID)
	b := list("user-b", "")
	assert.Empty(t, b.Own, "B doesn't see A's own agreement")
	assert.True(t, list("admin", roleOrgAdmin).CanManage)

	// DELETE: B can't withdraw A's (not found), nor a member the
	// organization's (403); A withdraws their own.
	withdraw := env.srv.handleWithdrawEffectAgreement()
	rr = agreementCall(t, withdraw, http.MethodDelete, "/api/effect-agreements/"+own.ID, nil, hostedHeaders("user-b", ""), map[string]string{"agreement_id": own.ID})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	rr = agreementCall(t, withdraw, http.MethodDelete, "/api/effect-agreements/"+orgAgreement.ID, nil, hostedHeaders("user-a", ""), map[string]string{"agreement_id": orgAgreement.ID})
	assert.Equal(t, http.StatusForbidden, rr.Code)
	rr = agreementCall(t, withdraw, http.MethodDelete, "/api/effect-agreements/"+own.ID, nil, hostedHeaders("user-a", ""), map[string]string{"agreement_id": own.ID})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotNil(t, decodeJSON[store.DependencyEffectAgreement](t, rr).WithdrawnAt)
	rr = agreementCall(t, withdraw, http.MethodDelete, "/api/effect-agreements/"+own.ID, nil, hostedHeaders("user-a", ""), map[string]string{"agreement_id": own.ID})
	assert.Equal(t, http.StatusNotFound, rr.Code, "already withdrawn")

	// The admin withdraws the organization's: the next launch asks again.
	rr = agreementCall(t, withdraw, http.MethodDelete, "/api/effect-agreements/"+orgAgreement.ID, nil, hostedHeaders("admin", roleOrgAdmin), map[string]string{"agreement_id": orgAgreement.ID})
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "missing", status("user-a"))
	assert.Equal(t, "missing", status("user-b"))
	model := store.FromGuildSpec(scholarSpec(), testOrgID, "user-b")
	assert.NotNil(t, env.srv.blockedRequirements(model, nil), "the next relaunch is refused")
}

func TestAgreementToAnAgentClassEffect(t *testing.T) {
	env := newEffectsEnv(t, true, nil)
	env.srv.localUI = newLocalUIState(localIdentity{UserID: "local-user", UserName: "Me", OrganizationID: testOrgID, OrganizationName: "Mine"})
	env.srv.configurationError = nil
	response, err := env.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "local-user"})
	require.NoError(t, err)
	reader := findEffect(t, effectRows(response.Requirements), "platform:"+testWebReader, registry.EffectBrowserProfile)
	// The Allow action's body is what the endpoint takes.
	rr := agreementCall(t, env.srv.handleRecordEffectAgreement(), http.MethodPost, reader.Action.Href, reader.Action.Body, nil, nil)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	response, err = env.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "local-user"})
	require.NoError(t, err)
	assert.Equal(t, "configured", findEffect(t, effectRows(response.Requirements), "platform:"+testWebReader, registry.EffectBrowserProfile).Status)
}
