package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const IntegrationRequestHeader = "X-Integration-Request-Key"
const IntegrationBillingProtocol = "bounded-v1"

var ErrIntegrationRequestConflict = errors.New("integration request state or payload conflict")
var ErrIntegrationRequestBudget = errors.New("integration request budget insufficient")
var ErrIntegrationRequestConcurrency = errors.New("integration request concurrency limit reached")

const IntegrationBillingModeOverdraft = "overdraft"

// Requests still running after the partner's own inference timeout stop counting
// toward the concurrency limit, so an orphaned request cannot block the account.
const integrationInflightWindowSeconds = 900
const integrationMaxInflightLimit = 100

func validIntegrationQuotaUnit(unit float64) bool {
	// Every provider quota unit must be exactly representable in micro-USD.
	return !math.IsNaN(unit) && !math.IsInf(unit, 0) && unit >= 1 && unit <= 1000000 &&
		unit == math.Trunc(unit) && 1000000%int(unit) == 0
}

func supportedIntegrationPath(path string) bool {
	return path == "/v1/chat/completions" || path == "/v1/responses" || path == "/v1/messages"
}

func validIntegrationAuthorization(req dto.IntegrationRequestInput) bool {
	digest, err := hex.DecodeString(req.BodySHA256)
	return err == nil && len(digest) == sha256.Size && req.BodySHA256 == strings.ToLower(req.BodySHA256) &&
		req.MaxQuota > 0 && req.MaxQuota <= 1000000000000 && len(req.RequestKey) > 0 &&
		len(req.RequestKey) <= 128 && supportedIntegrationPath(req.Path) && validIntegrationBillingMode(req)
}

func validIntegrationBillingMode(req dto.IntegrationRequestInput) bool {
	switch req.BillingMode {
	case "":
		return req.MaxInflight == 0
	case IntegrationBillingModeOverdraft:
		return req.MaxInflight >= 1 && req.MaxInflight <= integrationMaxInflightLimit
	default:
		return false
	}
}

func sameIntegrationAuthorization(request model.IntegrationRequest, req dto.IntegrationRequestInput) bool {
	return request.Path == req.Path && request.BodySHA256 == req.BodySHA256 && request.MaxQuota == req.MaxQuota &&
		request.QuotaPerUsd == req.QuotaPerUsd && request.BillingMode == req.BillingMode && request.MaxInflight == req.MaxInflight
}

func integrationOverdraft(request *model.IntegrationRequest) bool {
	return request != nil && request.BillingMode == IntegrationBillingModeOverdraft
}

func requestAccount(db *gorm.DB, integrationId, externalId string) (*model.IntegrationAccount, error) {
	integrationId, err := NormalizeIntegrationId(integrationId)
	if err != nil {
		return nil, err
	}
	externalId, key, err := integrationExternalIdentity(externalId)
	if err != nil {
		return nil, err
	}
	account, _, _, err := loadIntegrationAccount(db, integrationId, externalId, key)
	return account, err
}

// PrepareIntegrationRequest stores immutable authorization. No model call is made.
// Only accounts explicitly provisioned with bounded billing can use this protocol.
func PrepareIntegrationRequest(integrationId string, req dto.IntegrationRequestInput) (model.IntegrationRequest, error) {
	var result model.IntegrationRequest
	if !validIntegrationQuotaUnit(req.QuotaPerUsd) || req.QuotaPerUsd != common.QuotaPerUnit || !validIntegrationAuthorization(req) {
		return result, ErrIntegrationRequestConflict
	}
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		account, err := requestAccount(tx, integrationId, req.ExternalUserId)
		if err != nil {
			return err
		}
		// Serialize creation against cancellation tombstones and model claims.
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(account, account.Id).Error; err != nil {
			return err
		}
		if account.BillingProtocol != IntegrationBillingProtocol || account.BillingSuspended {
			return ErrIntegrationRequestConflict
		}
		result = model.IntegrationRequest{
			AccountId: account.Id, RequestKey: req.RequestKey, Path: req.Path,
			BodySHA256: req.BodySHA256, MaxQuota: req.MaxQuota, QuotaPerUsd: req.QuotaPerUsd,
			BillingMode: req.BillingMode, MaxInflight: req.MaxInflight,
			State: "ready", CreatedTime: common.GetTimestamp(),
		}
		inserted := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&result)
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected == 0 {
			// The conflicting cancellation may have committed after our initial
			// account read. A current read is required under MySQL repeatable-read.
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("account_id = ? AND request_key = ?", account.Id, req.RequestKey).First(&result).Error; err != nil {
				return err
			}
			if !sameIntegrationAuthorization(result, req) {
				return ErrIdempotencyConflict
			}
		}
		return nil
	})
	return result, err
}

func GetIntegrationRequest(integrationId string, req dto.IntegrationRequestInput) (model.IntegrationRequest, error) {
	var result model.IntegrationRequest
	account, err := requestAccount(model.DB, integrationId, req.ExternalUserId)
	if err != nil {
		return result, err
	}
	err = model.DB.Where("account_id = ? AND request_key = ?", account.Id, req.RequestKey).First(&result).Error
	if err == nil && result.State == "settling" {
		// Query is a recovery command: a persisted bill can finish after a process
		// restart without replaying inference or trusting an amount from the caller.
		if err = settleIntegrationRequest(result.Id, result.ActualQuota); err != nil {
			return result, err
		}
		err = model.DB.First(&result, result.Id).Error
	}
	return result, err
}

// Cancel only an unclaimed authorization. Running requests must be reconciled.
func CancelIntegrationRequest(integrationId string, req dto.IntegrationRequestInput) (model.IntegrationRequest, error) {
	var result model.IntegrationRequest
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		account, err := requestAccount(tx, integrationId, req.ExternalUserId)
		if err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(account, account.Id).Error; err != nil {
			return err
		}
		if account.BillingProtocol != IntegrationBillingProtocol {
			return ErrIntegrationRequestConflict
		}
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("account_id = ? AND request_key = ?", account.Id, req.RequestKey).First(&result).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if !validIntegrationAuthorization(req) || !validIntegrationQuotaUnit(req.QuotaPerUsd) {
				return ErrIntegrationRequestConflict
			}
			// A durable tombstone proves this key cannot execute even if prepare
			// arrives after the cancellation response. It does not reserve funds.
			result = model.IntegrationRequest{AccountId: account.Id, RequestKey: req.RequestKey,
				Path: req.Path, BodySHA256: req.BodySHA256, MaxQuota: req.MaxQuota,
				QuotaPerUsd: req.QuotaPerUsd, BillingMode: req.BillingMode, MaxInflight: req.MaxInflight, State: "cancelled",
				CreatedTime: common.GetTimestamp(), SettledTime: common.GetTimestamp()}
			return tx.Create(&result).Error
		}
		if err != nil {
			return err
		}
		if req.Path != "" && !sameIntegrationAuthorization(result, req) {
			return ErrIdempotencyConflict
		}
		if result.State == "cancelled" {
			return nil
		}
		if result.State != "ready" {
			return ErrIntegrationRequestConflict
		}
		updated := tx.Model(&result).Where("state = ?", "ready").Updates(map[string]interface{}{"state": "cancelled", "settled_time": common.GetTimestamp()})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrIntegrationRequestConflict
		}
		result.State = "cancelled"
		return nil
	})
	return result, err
}

// ValidateIntegrationBillingRoute prevents controlled users bypassing the request
// ledger through other tokens, unbudgeted requests, free models or task APIs.
func ValidateIntegrationBillingRoute(c *gin.Context, userId int) error {
	var accounts []model.IntegrationAccount
	if err := model.DB.Where("user_id = ?", userId).Find(&accounts).Error; err != nil {
		return err
	}
	for _, account := range accounts {
		if account.BillingProtocol == IntegrationBillingProtocol {
			if account.BillingSuspended || c.Request.Method != http.MethodPost || !supportedIntegrationPath(c.Request.URL.Path) ||
				c.GetHeader(IntegrationRequestHeader) == "" || c.GetInt("token_id") != account.TokenId {
				return ErrIntegrationRequestConflict
			}
			return nil
		}
	}
	if c.GetHeader(IntegrationRequestHeader) != "" {
		return ErrIntegrationRequestConflict
	}
	return nil
}

func claimIntegrationBilling(c *gin.Context, info *relaycommon.RelayInfo, estimated int) (*BillingSession, *types.NewAPIError) {
	body, err := common.GetBodyStorage(c)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	hash := sha256.New()
	if _, err = io.Copy(hash, body); err != nil {
		return nil, types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	_, _ = body.Seek(0, io.SeekStart)
	digest := hex.EncodeToString(hash.Sum(nil))
	var request model.IntegrationRequest
	var account model.IntegrationAccount
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ? AND token_id = ? AND billing_protocol = ?", info.UserId, info.TokenId, IntegrationBillingProtocol).First(&account).Error; err != nil {
			return err
		}
		if account.BillingSuspended {
			return ErrIntegrationRequestConflict
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("account_id = ? AND request_key = ?", account.Id, c.GetHeader(IntegrationRequestHeader)).First(&request).Error; err != nil {
			return err
		}
		if request.State != "ready" || request.Path != c.Request.URL.Path || request.BodySHA256 != digest {
			return ErrIntegrationRequestConflict
		}
		overdraft := integrationOverdraft(&request)
		// Overdraft requests are charged after inference, so the pre-inference
		// estimate no longer gates them; MaxQuota stays an audit ceiling.
		if (!overdraft && request.MaxQuota < estimated) || request.QuotaPerUsd != common.QuotaPerUnit {
			return ErrIntegrationRequestBudget
		}
		if info.TieredBillingSnapshot != nil && info.TieredBillingSnapshot.QuotaPerUnit != request.QuotaPerUsd {
			return ErrIntegrationRequestBudget
		}
		// Conditional writes protect balances on SQLite as well as row-locking databases.
		claimed := tx.Model(&request).Where("state = ?", "ready").Updates(map[string]interface{}{"state": "running", "provider_request_id": info.RequestId})
		if claimed.Error != nil {
			return claimed.Error
		}
		if claimed.RowsAffected != 1 {
			return ErrIntegrationRequestConflict
		}
		if overdraft {
			return claimIntegrationOverdraftTx(tx, info, &account, &request)
		}
		user := tx.Model(&model.User{}).Where("id = ? AND status = ? AND quota >= ?", info.UserId, common.UserStatusEnabled, request.MaxQuota).Update("quota", gorm.Expr("quota - ?", request.MaxQuota))
		if user.Error != nil {
			return user.Error
		}
		if user.RowsAffected != 1 {
			return ErrIntegrationRequestBudget
		}
		token := tx.Model(&model.Token{}).Where("id = ? AND user_id = ? AND status = ? AND (expired_time = -1 OR expired_time > ?) AND (unlimited_quota = ? OR remain_quota >= ?)", info.TokenId, info.UserId, common.TokenStatusEnabled, common.GetTimestamp(), true, request.MaxQuota).Update("remain_quota", gorm.Expr("remain_quota - ?", request.MaxQuota))
		if token.Error != nil {
			return token.Error
		}
		if token.RowsAffected != 1 {
			return ErrIntegrationRequestBudget
		}
		request.State = "running"
		return nil
	})
	if errors.Is(err, ErrIntegrationRequestConcurrency) {
		return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeIntegrationConcurrencyLimited, http.StatusTooManyRequests, types.ErrOptionWithSkipRetry())
	}
	if err != nil {
		return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusConflict, types.ErrOptionWithSkipRetry())
	}
	held := request.MaxQuota
	if integrationOverdraft(&request) {
		held = 0
	} else {
		invalidateIntegrationBillingCache(info.UserId)
	}
	info.FinalPreConsumedQuota, info.BillingSource = held, BillingSourceWallet
	return &BillingSession{relayInfo: info, integrationRequest: &request, preConsumedQuota: held}, nil
}

// claimIntegrationOverdraftTx admits a request while the wallet and token are
// still positive and fewer than MaxInflight recent requests are running. Nothing
// is deducted here; settlement charges the actual cost. The caller holds the
// account row lock, which serializes the concurrency count.
func claimIntegrationOverdraftTx(tx *gorm.DB, info *relaycommon.RelayInfo, account *model.IntegrationAccount, request *model.IntegrationRequest) error {
	var running int64
	since := common.GetTimestamp() - integrationInflightWindowSeconds
	if err := tx.Model(&model.IntegrationRequest{}).
		Where("account_id = ? AND state = ? AND id <> ? AND created_time >= ?", account.Id, "running", request.Id, since).
		Count(&running).Error; err != nil {
		return err
	}
	if running >= int64(request.MaxInflight) {
		return ErrIntegrationRequestConcurrency
	}
	var funded int64
	if err := tx.Model(&model.User{}).Where("id = ? AND status = ? AND quota > 0", info.UserId, common.UserStatusEnabled).Count(&funded).Error; err != nil {
		return err
	}
	if funded != 1 {
		return ErrIntegrationRequestBudget
	}
	if err := tx.Model(&model.Token{}).Where("id = ? AND user_id = ? AND status = ? AND (expired_time = -1 OR expired_time > ?) AND (unlimited_quota = ? OR remain_quota > 0)", info.TokenId, info.UserId, common.TokenStatusEnabled, common.GetTimestamp(), true).Count(&funded).Error; err != nil {
		return err
	}
	if funded != 1 {
		return ErrIntegrationRequestBudget
	}
	request.State = "running"
	return nil
}

func invalidateIntegrationBillingCache(userId int) {
	if err := model.InvalidateUserCache(userId); err != nil {
		common.SysLog("integration billing user cache invalidation failed")
	}
	if err := model.InvalidateUserTokensCache(userId); err != nil {
		common.SysLog("integration billing token cache invalidation failed")
	}
}

// Persist the final amount before attempting wallet changes. A failed wallet
// transaction leaves a settling record that a later query can safely complete.
func recordIntegrationSettlement(requestId int, actual int) error {
	if actual < 0 {
		return ErrIntegrationRequestConflict
	}
	return model.DB.Transaction(func(tx *gorm.DB) error {
		return recordIntegrationSettlementTx(tx, requestId, actual)
	})
}

func recordIntegrationSettlementTx(tx *gorm.DB, requestId int, actual int) error {
	var request model.IntegrationRequest
	if err := tx.First(&request, requestId).Error; err != nil {
		return err
	}
	var account model.IntegrationAccount
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&account, request.AccountId).Error; err != nil {
		return err
	}
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&request, requestId).Error; err != nil {
		return err
	}
	if request.State == "settling" || request.State == "settled" || request.State == "disputed" {
		if request.ActualQuota != actual {
			return ErrIdempotencyConflict
		}
		return nil
	}
	if request.State != "running" && request.State != "unresolved" {
		return ErrIntegrationRequestConflict
	}
	if actual > request.MaxQuota && !integrationOverdraft(&request) {
		if err := tx.Model(&account).Update("billing_suspended", true).Error; err != nil {
			return err
		}
	}
	updated := tx.Model(&request).Where("state IN ?", []string{"running", "unresolved"}).Updates(map[string]interface{}{"state": "settling", "actual_quota": actual})
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return ErrIntegrationRequestConflict
	}
	return nil
}

// The wallet, token, counters and terminal state still commit atomically.
func settleIntegrationRequest(requestId int, actual int) error {
	if err := recordIntegrationSettlement(requestId, actual); err != nil {
		return err
	}
	var userId int
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		var request model.IntegrationRequest
		if err := tx.First(&request, requestId).Error; err != nil {
			return err
		}
		// Match claim's account -> request lock order.
		var account model.IntegrationAccount
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&account, request.AccountId).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&request, requestId).Error; err != nil {
			return err
		}
		if request.State == "settled" || request.State == "disputed" {
			if request.ActualQuota != actual {
				return ErrIdempotencyConflict
			}
			return nil
		}
		if request.State != "settling" || request.ActualQuota != actual {
			return ErrIntegrationRequestConflict
		}
		userId = account.UserId
		overdraft := integrationOverdraft(&request)
		if actual > request.MaxQuota && overdraft {
			common.SysLog(fmt.Sprintf("integration overdraft request %d exceeded its audit ceiling: actual=%d max=%d", request.Id, actual, request.MaxQuota))
		}
		if actual > request.MaxQuota && !overdraft {
			// Keep the full computed cost and original hold; no unauthorized extra debit.
			if err := tx.Model(&account).Update("billing_suspended", true).Error; err != nil {
				return err
			}
			return tx.Model(&request).Updates(map[string]interface{}{"state": "disputed", "actual_quota": actual, "settled_time": common.GetTimestamp()}).Error
		}
		// Hold mode returns the unused hold. Overdraft held nothing, so the whole
		// actual cost is debited and the wallet may become negative.
		held := request.MaxQuota
		if overdraft {
			held = 0
		}
		refund := held - actual
		updated := tx.Model(&request).Where("state = ?", "settling").Updates(map[string]interface{}{"state": "settled", "charged_quota": actual, "settled_time": common.GetTimestamp()})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrIntegrationRequestConflict
		}
		user := tx.Model(&model.User{}).Where("id = ?", account.UserId).Updates(map[string]interface{}{
			"quota":         gorm.Expr("quota + ?", refund),
			"used_quota":    gorm.Expr("used_quota + ?", actual),
			"request_count": gorm.Expr("request_count + 1"),
		})
		if user.Error != nil {
			return user.Error
		}
		if user.RowsAffected != 1 {
			return ErrIntegrationRequestConflict
		}
		token := tx.Model(&model.Token{}).Where("id = ?", account.TokenId).Updates(map[string]interface{}{"remain_quota": gorm.Expr("remain_quota + ?", refund), "used_quota": gorm.Expr("used_quota + ?", actual)})
		if token.Error != nil {
			return token.Error
		}
		if token.RowsAffected != 1 {
			return ErrIntegrationRequestConflict
		}
		// Preserve administrative disables and expiration; only a funded token
		// exhausted by the temporary hold may become enabled again.
		if err := tx.Model(&model.Token{}).Where("id = ? AND status = ? AND remain_quota > 0 AND (expired_time = -1 OR expired_time > ?)", account.TokenId, common.TokenStatusExhausted, common.GetTimestamp()).Update("status", common.TokenStatusEnabled).Error; err != nil {
			return err
		}
		return nil
	})
	if err == nil && userId != 0 {
		invalidateIntegrationBillingCache(userId)
	}
	return err
}

func integrationBudgetError() error {
	return fmt.Errorf("%w: supplementary reservation denied", ErrIntegrationRequestBudget)
}

func integrationBilling(info *relaycommon.RelayInfo) bool {
	session, ok := info.Billing.(*BillingSession)
	return ok && session.integrationRequest != nil
}

func billingQuotaPerUnit(info *relaycommon.RelayInfo) float64 {
	if info != nil {
		if session, ok := info.Billing.(*BillingSession); ok && session.integrationRequest != nil {
			return session.integrationRequest.QuotaPerUsd
		}
	}
	return common.QuotaPerUnit
}
