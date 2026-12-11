package dto

type IntegrationCredentialRecoveryRequest struct {
	ExternalUserId  string `json:"external_user_id" binding:"required,max=512"`
	ExpectedUserId  int    `json:"expected_user_id" binding:"required,min=1"`
	ExpectedTokenId int    `json:"expected_token_id" binding:"required,min=1"`
}

type IntegrationProvisionRequest struct {
	BillingProtocol string  `json:"billing_protocol,omitempty"`
	ExternalUserId  string  `json:"external_user_id"`
	DisplayName     string  `json:"display_name"`
	InitialQuota    int     `json:"initial_quota"`
	InitialUsd      float64 `json:"initial_usd"`
}

type IntegrationTopUpRequest struct {
	ExternalUserId string  `json:"external_user_id"`
	AmountQuota    int     `json:"amount_quota"`
	AmountUsd      float64 `json:"amount_usd"`
	IdempotencyKey string  `json:"idempotency_key"`
}

type IntegrationTokenView struct {
	Id             int    `json:"id"`
	Name           string `json:"name"`
	ApiKey         string `json:"api_key,omitempty"`
	RemainQuota    int    `json:"remain_quota"`
	UsedQuota      int    `json:"used_quota"`
	UnlimitedQuota bool   `json:"unlimited_quota"`
}

type IntegrationBalanceView struct {
	IntegrationId  string               `json:"integration_id"`
	ExternalUserId string               `json:"external_user_id"`
	UserId         int                  `json:"user_id"`
	Username       string               `json:"username"`
	Quota          int                  `json:"quota"`
	UsedQuota      int                  `json:"used_quota"`
	QuotaPerUsd    float64              `json:"quota_per_usd"`
	BalanceUsd     float64              `json:"balance_usd"`
	UsedUsd        float64              `json:"used_usd"`
	Replayed       bool                 `json:"replayed,omitempty"`
	Token          IntegrationTokenView `json:"token"`
}

// IntegrationRequestInput is a server-to-server authorization, not a model prompt.
type IntegrationRequestInput struct {
	ExternalUserId string `json:"external_user_id"`
	RequestKey     string `json:"request_key"`
	Path           string `json:"path"`
	BodySHA256     string `json:"body_sha256"`
	MaxQuota       int    `json:"max_quota"`
	// Required for prepare and when cancelling a missing authorization.
	QuotaPerUsd float64 `json:"quota_per_usd,omitempty"`
	// Optional. "overdraft" requires MaxInflight; omission keeps the hold mode.
	BillingMode string `json:"billing_mode,omitempty"`
	MaxInflight int    `json:"max_inflight,omitempty"`
}

// Zero is an explicit final-cost decision; omission must never mean zero.
type IntegrationRequestReconciliationInput struct {
	ProviderRequestId string `json:"provider_request_id"`
	ActualQuota       *int   `json:"actual_quota"`
	EvidenceRef       string `json:"evidence_ref"`
	Reason            string `json:"reason"`
}
