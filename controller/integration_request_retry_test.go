package controller

import (
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestIntegrationRequestBoundedRequestDoesNotRetryUnknownExecution(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	c.Request.Header.Set(service.IntegrationRequestHeader, "one-authorized-attempt")
	failure := types.NewErrorWithStatusCode(errors.New("upstream returned 502 after execution became uncertain"), types.ErrorCodeDoRequestFailed, 502)
	require.False(t, shouldRetry(c, failure, 1), "another upstream execution must require another recorded attempt")
	c.Request.Header.Del(service.IntegrationRequestHeader)
	require.True(t, shouldRetry(c, failure, 1), "ordinary accounts retain their existing retry policy")
}

func TestIntegrationRequestRetriesOnlyUpstreamRejectionBeforeOutput(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Request.Header.Set(service.IntegrationRequestHeader, "one-authorized-attempt")
	busy := types.NewOpenAIError(errors.New("Service is too busy"), types.ErrorCodeBadResponseStatusCode, 503)
	busy.MarkUpstreamRejected()
	require.True(t, shouldRetry(c, busy, 1), "a refused attempt produced nothing and may move to another channel")
	c.Writer.WriteHeader(200)
	_, _ = c.Writer.Write([]byte("data: {}\n\n"))
	require.False(t, shouldRetry(c, busy, 1), "once output reached the client the attempt is final")
}
