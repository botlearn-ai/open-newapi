package service

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func upstreamRejection(status int) *types.NewAPIError {
	resp := &http.Response{StatusCode: status, Header: http.Header{}}
	resp.Body = ioNopCloser(`{"error":{"message":"Service is too busy","type":"service_unavailable_error"}}`)
	return RelayErrorHandler(httptest.NewRequest("POST", "/", nil).Context(), resp, false)
}

func relayContext() (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	return c, rec
}

func TestRelayErrorHandlerMarksUpstreamRejection(t *testing.T) {
	require.True(t, upstreamRejection(http.StatusServiceUnavailable).IsUpstreamRejected())
	require.False(t, types.NewOpenAIError(errors.New("dial timeout"), types.ErrorCodeDoRequestFailed, 500).IsUpstreamRejected())
}

func TestIntegrationRequestUpstreamRejectionSettlesAtZero(t *testing.T) {
	db, req, info := setupIntegrationRequestTest(t)
	_, err := PrepareIntegrationRequest("course", req)
	require.NoError(t, err)
	session := claimTestRequest(t, req, info)
	assertIntegrationBalance(t, db, 700, 0)
	info.LastError = upstreamRejection(http.StatusServiceUnavailable)
	c, _ := relayContext()
	session.Refund(c)
	final, err := GetIntegrationRequest("course", req)
	require.NoError(t, err)
	require.Equal(t, "settled", final.State)
	require.Equal(t, 0, final.ActualQuota)
	require.Equal(t, 0, final.ChargedQuota)
	require.NotZero(t, final.SettledTime)
	assertIntegrationBalance(t, db, 1000, 0)
}

func TestIntegrationRequestWithoutUpstreamAttemptSettlesAtZero(t *testing.T) {
	db, req, info := setupIntegrationRequestTest(t)
	_, err := PrepareIntegrationRequest("course", req)
	require.NoError(t, err)
	session := claimTestRequest(t, req, info)
	c, _ := relayContext()
	session.Refund(c) // e.g. no channel available after the claim
	final, err := GetIntegrationRequest("course", req)
	require.NoError(t, err)
	require.Equal(t, "settled", final.State)
	assertIntegrationBalance(t, db, 1000, 0)
}

func TestIntegrationRequestAmbiguousFailuresKeepHold(t *testing.T) {
	cases := map[string]func(*gin.Context) *types.NewAPIError{
		"transport failure": func(*gin.Context) *types.NewAPIError {
			return types.NewOpenAIError(errors.New("upstream error: do request failed"), types.ErrorCodeDoRequestFailed, 500)
		},
		"failure after output": func(c *gin.Context) *types.NewAPIError {
			c.Writer.WriteHeader(http.StatusOK)
			_, _ = c.Writer.Write([]byte("data: {}\n\n"))
			return upstreamRejection(http.StatusServiceUnavailable)
		},
	}
	for name, failure := range cases {
		t.Run(name, func(t *testing.T) {
			db, req, info := setupIntegrationRequestTest(t)
			_, err := PrepareIntegrationRequest("course", req)
			require.NoError(t, err)
			session := claimTestRequest(t, req, info)
			c, _ := relayContext()
			info.LastError = failure(c)
			session.Refund(c)
			pending, err := GetIntegrationRequest("course", req)
			require.NoError(t, err)
			require.Equal(t, "unresolved", pending.State)
			assertIntegrationBalance(t, db, 700, 0)
		})
	}
}

func ioNopCloser(body string) io.ReadCloser { return io.NopCloser(strings.NewReader(body)) }
