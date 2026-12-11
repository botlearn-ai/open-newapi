package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func overdraftRequest(req dto.IntegrationRequestInput, key string, maxInflight int) dto.IntegrationRequestInput {
	req.RequestKey = key
	req.BillingMode = IntegrationBillingModeOverdraft
	req.MaxInflight = maxInflight
	return req
}

func claimWithEstimate(t *testing.T, req dto.IntegrationRequestInput, info *relaycommon.RelayInfo, estimated int) (*BillingSession, *types.NewAPIError) {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", req.Path, strings.NewReader(`{"model":"test"}`))
	c.Request.Header.Set(IntegrationRequestHeader, req.RequestKey)
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	return claimIntegrationBilling(c, info, estimated)
}

func TestIntegrationOverdraftPrepareValidation(t *testing.T) {
	_, req, _ := setupIntegrationRequestTest(t)

	missingLimit := overdraftRequest(req, "no-limit", 0)
	_, err := PrepareIntegrationRequest("course", missingLimit)
	require.ErrorIs(t, err, ErrIntegrationRequestConflict)

	unknownMode := req
	unknownMode.RequestKey, unknownMode.BillingMode = "unknown", "postpaid"
	_, err = PrepareIntegrationRequest("course", unknownMode)
	require.ErrorIs(t, err, ErrIntegrationRequestConflict)

	holdWithLimit := req
	holdWithLimit.RequestKey, holdWithLimit.MaxInflight = "hold-limit", 3
	_, err = PrepareIntegrationRequest("course", holdWithLimit)
	require.ErrorIs(t, err, ErrIntegrationRequestConflict)

	overdraft := overdraftRequest(req, "overdraft-1", 5)
	prepared, err := PrepareIntegrationRequest("course", overdraft)
	require.NoError(t, err)
	require.Equal(t, IntegrationBillingModeOverdraft, prepared.BillingMode)
	require.Equal(t, 5, prepared.MaxInflight)

	// Replaying the same key in another billing mode is a different authorization.
	switched := overdraft
	switched.BillingMode, switched.MaxInflight = "", 0
	_, err = PrepareIntegrationRequest("course", switched)
	require.ErrorIs(t, err, ErrIdempotencyConflict)
}

func TestIntegrationOverdraftChargesOnlyActualCost(t *testing.T) {
	db, req, info := setupIntegrationRequestTest(t)
	overdraft := overdraftRequest(req, "overdraft-actual", 5)
	prepared, err := PrepareIntegrationRequest("course", overdraft)
	require.NoError(t, err)

	// The estimate exceeds MaxQuota; overdraft admission ignores it.
	session, apiErr := claimWithEstimate(t, overdraft, info, 10*overdraft.MaxQuota)
	require.Nil(t, apiErr)
	require.Equal(t, 0, session.GetPreConsumedQuota())
	require.NoError(t, session.Reserve(10*overdraft.MaxQuota))
	assertIntegrationBalance(t, db, 1000, 0)

	require.NoError(t, session.Settle(120))
	assertIntegrationBalance(t, db, 880, 120)
	var stored model.IntegrationRequest
	require.NoError(t, db.First(&stored, prepared.Id).Error)
	require.Equal(t, "settled", stored.State)
	require.Equal(t, 120, stored.ChargedQuota)
}

func TestIntegrationOverdraftCanGoNegativeWithoutSuspension(t *testing.T) {
	db, req, info := setupIntegrationRequestTest(t)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Update("quota", 50).Error)
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).Update("remain_quota", 50).Error)

	first := overdraftRequest(req, "overdraft-negative", 5)
	prepared, err := PrepareIntegrationRequest("course", first)
	require.NoError(t, err)
	session, apiErr := claimWithEstimate(t, first, info, 100)
	require.Nil(t, apiErr)
	// The actual cost is above the audit ceiling: charge it, keep the account usable.
	require.NoError(t, session.Settle(first.MaxQuota+100))
	assertIntegrationBalance(t, db, 50-first.MaxQuota-100, first.MaxQuota+100)
	var account model.IntegrationAccount
	require.NoError(t, db.First(&account, 1).Error)
	require.False(t, account.BillingSuspended)
	var stored model.IntegrationRequest
	require.NoError(t, db.First(&stored, prepared.Id).Error)
	require.Equal(t, "settled", stored.State)
	require.Equal(t, first.MaxQuota+100, stored.ChargedQuota)

	// A negative wallet admits nothing more until it is funded again.
	next := overdraftRequest(req, "overdraft-after-negative", 5)
	_, err = PrepareIntegrationRequest("course", next)
	require.NoError(t, err)
	_, apiErr = claimWithEstimate(t, next, info, 100)
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusConflict, apiErr.StatusCode)
	assertIntegrationBalance(t, db, 50-first.MaxQuota-100, first.MaxQuota+100)
}

func TestIntegrationOverdraftLimitsRecentRunningRequests(t *testing.T) {
	db, req, info := setupIntegrationRequestTest(t)
	sessions := make([]*BillingSession, 0, 2)
	for _, key := range []string{"inflight-1", "inflight-2"} {
		item := overdraftRequest(req, key, 2)
		_, err := PrepareIntegrationRequest("course", item)
		require.NoError(t, err)
		session, apiErr := claimWithEstimate(t, item, info, 100)
		require.Nil(t, apiErr)
		sessions = append(sessions, session)
	}

	third := overdraftRequest(req, "inflight-3", 2)
	_, err := PrepareIntegrationRequest("course", third)
	require.NoError(t, err)
	_, apiErr := claimWithEstimate(t, third, info, 100)
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
	require.Equal(t, types.ErrorCodeIntegrationConcurrencyLimited, apiErr.GetErrorCode())
	var rejected model.IntegrationRequest
	require.NoError(t, db.Where("request_key = ?", third.RequestKey).First(&rejected).Error)
	require.Equal(t, "ready", rejected.State)

	// Finishing one request frees a slot for the same authorization.
	require.NoError(t, sessions[0].Settle(10))
	_, apiErr = claimWithEstimate(t, third, info, 100)
	require.Nil(t, apiErr)

	// A request running past the window no longer occupies a slot.
	require.NoError(t, db.Model(&model.IntegrationRequest{}).Where("request_key = ?", "inflight-2").
		Update("created_time", common.GetTimestamp()-integrationInflightWindowSeconds-1).Error)
	fourth := overdraftRequest(req, "inflight-4", 2)
	_, err = PrepareIntegrationRequest("course", fourth)
	require.NoError(t, err)
	_, apiErr = claimWithEstimate(t, fourth, info, 100)
	require.Nil(t, apiErr)
	assertIntegrationBalance(t, db, 990, 10)
}

func TestIntegrationHoldModeUnchangedByOverdraftSupport(t *testing.T) {
	db, req, info := setupIntegrationRequestTest(t)
	_, err := PrepareIntegrationRequest("course", req)
	require.NoError(t, err)
	_, apiErr := claimWithEstimate(t, req, info, req.MaxQuota+1)
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusConflict, apiErr.StatusCode)

	held := req
	held.RequestKey = "hold-ok"
	_, err = PrepareIntegrationRequest("course", held)
	require.NoError(t, err)
	session, apiErr := claimWithEstimate(t, held, info, 100)
	require.Nil(t, apiErr)
	assertIntegrationBalance(t, db, 1000-held.MaxQuota, 0)
	require.Error(t, session.Reserve(held.MaxQuota+1))
	require.NoError(t, session.Settle(held.MaxQuota+1))
	var account model.IntegrationAccount
	require.NoError(t, db.First(&account, 1).Error)
	require.True(t, account.BillingSuspended)
}
