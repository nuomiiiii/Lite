package billing

import (
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	"gorm.io/gorm"
)

var billingCacheVersion atomic.Uint64

// CacheVersion returns a monotonically increasing generation counter bumped
// whenever billing data, FX snapshots, or client billing metadata changes.
func CacheVersion() uint64 {
	return billingCacheVersion.Load()
}

// InvalidateCache invalidates cached billing views (such as dashboard overview).
func InvalidateCache() {
	billingCacheVersion.Add(1)
}

const (
	PriceSourceMigration  = "migration"
	PriceSourceClientEdit = "client_edit"
	PriceSourceRenewal    = "renewal"
)

func EnsureInitialPriceVersions(db *gorm.DB, effectiveAt time.Time) error {
	effectiveAt = effectiveAt.UTC()
	created := 0
	err := db.Transaction(func(tx *gorm.DB) error {
		var clients []models.Client
		if err := tx.Find(&clients).Error; err != nil {
			return fmt.Errorf("list clients for billing migration: %w", err)
		}
		if len(clients) == 0 {
			return nil
		}
		var existingClients []string
		if err := tx.Model(&models.BillingPriceVersion{}).Distinct("client").Pluck("client", &existingClients).Error; err != nil {
			return err
		}
		existingSet := make(map[string]struct{}, len(existingClients))
		for _, uuid := range existingClients {
			existingSet[uuid] = struct{}{}
		}
		var fxCache fxSnapshotLookup
		for _, client := range clients {
			if _, ok := existingSet[client.UUID]; ok {
				continue
			}
			version, err := priceVersionFromClientWithFX(tx, &fxCache, client, PriceSourceMigration, effectiveAt)
			if err != nil {
				return fmt.Errorf("create initial billing version for %s: %w", client.UUID, err)
			}
			if err := tx.Create(&version).Error; err != nil {
				return fmt.Errorf("save initial billing version for %s: %w", client.UUID, err)
			}
			created++
		}
		return nil
	})
	if err == nil && created > 0 {
		InvalidateCache()
	}
	return err
}

func CapturePriceVersion(tx *gorm.DB, existing models.Client, updates map[string]interface{}, source string, effectiveAt time.Time) error {
	next, changed, err := clientAfterBillingUpdate(existing, updates)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	effectiveAt = effectiveAt.UTC()
	if err := tx.Model(&models.BillingPriceVersion{}).
		Where("client = ? AND effective_to IS NULL", existing.UUID).
		Update("effective_to", effectiveAt).Error; err != nil {
		return fmt.Errorf("close previous billing version: %w", err)
	}
	version, err := priceVersionFromClient(tx, next, source, effectiveAt)
	if err != nil {
		return err
	}
	if err := tx.Create(&version).Error; err != nil {
		return fmt.Errorf("create billing version: %w", err)
	}
	if source != PriceSourceMigration && version.PriceMicros > 0 && version.BillingCycleDays == -1 {
		priceChanged := next.Price != existing.Price || next.BillingCycle != existing.BillingCycle || next.Currency != existing.Currency
		if priceChanged {
			if _, err := createOneTimeEntry(tx, version, effectiveAt); err != nil {
				return err
			}
		}
	}
	InvalidateCache()
	return nil
}

func CloseOpenPriceVersions(tx *gorm.DB, clientUUID string, at time.Time) error {
	if strings.TrimSpace(clientUUID) == "" || !tx.Migrator().HasTable(&models.BillingPriceVersion{}) {
		return nil
	}
	res := tx.Model(&models.BillingPriceVersion{}).
		Where("client = ? AND effective_to IS NULL", clientUUID).
		Update("effective_to", at.UTC())
	if res.Error == nil && res.RowsAffected > 0 {
		InvalidateCache()
	}
	return res.Error
}

func CloseOrphanedPriceVersions(tx *gorm.DB, at time.Time) error {
	if !tx.Migrator().HasTable(&models.BillingPriceVersion{}) {
		return nil
	}
	res := tx.Model(&models.BillingPriceVersion{}).
		Where("effective_to IS NULL").
		Where("NOT EXISTS (SELECT 1 FROM clients WHERE clients.uuid = billing_price_versions.client)").
		Update("effective_to", at.UTC())
	if res.Error == nil && res.RowsAffected > 0 {
		InvalidateCache()
	}
	return res.Error
}

func priceVersionFromClient(db *gorm.DB, client models.Client, source string, effectiveAt time.Time) (models.BillingPriceVersion, error) {
	var fxCache fxSnapshotLookup
	return priceVersionFromClientWithFX(db, &fxCache, client, source, effectiveAt)
}

func priceVersionFromClientWithFX(db *gorm.DB, fx *fxSnapshotLookup, client models.Client, source string, effectiveAt time.Time) (models.BillingPriceVersion, error) {
	priceMicros, err := MicrosFromFloat(client.Price)
	if err != nil {
		return models.BillingPriceVersion{}, err
	}
	currency, valid := NormalizeCurrency(client.Currency)
	version := models.BillingPriceVersion{
		Client:           client.UUID,
		ClientName:       client.Name,
		Region:           client.Region,
		Group:            client.Group,
		PriceMicros:      priceMicros,
		Currency:         currency,
		CurrencyValid:    valid,
		BillingCycleDays: client.BillingCycle,
		ExpiredAt:        normalizeOptionalTime(client.ExpiredAt),
		EffectiveFrom:    effectiveAt.UTC(),
		Source:           source,
	}
	if err := attachPriceVersionFXWithLookup(db, fx, &version); err != nil {
		return models.BillingPriceVersion{}, err
	}
	return version, nil
}

func attachPriceVersionFXWithLookup(db *gorm.DB, fx *fxSnapshotLookup, version *models.BillingPriceVersion) error {
	if db == nil || version.PriceMicros <= 0 || !version.CurrencyValid {
		return nil
	}
	if version.FXSnapshotID != nil && version.USDPriceMicros != nil {
		return nil
	}
	snapshotID, usd, err := fx.convert(db, version.PriceMicros, version.Currency)
	if err != nil {
		return err
	}
	version.FXSnapshotID = snapshotID
	version.USDPriceMicros = usd
	return nil
}

// HasUnbackfilledFX reports whether any billable price version is missing an
// FX snapshot lock. Safe to run on read-only pools.
func HasUnbackfilledFX(db *gorm.DB) (bool, error) {
	var id uint64
	// Literal currency_valid = 1 matches partial index idx_billing_price_versions_unbackfilled_fx.
	err := db.Model(&models.BillingPriceVersion{}).
		Select("id").
		Where("fx_snapshot_id IS NULL AND price_micros > 0 AND currency_valid = 1").
		Limit(1).
		Scan(&id).Error
	if err != nil {
		return false, err
	}
	return id > 0, nil
}

func BackfillPriceVersionFX(db *gorm.DB) error {
	hasUnbackfilled, err := HasUnbackfilledFX(db)
	if err != nil {
		return fmt.Errorf("check billing versions missing FX snapshots: %w", err)
	}
	if !hasUnbackfilled {
		return nil
	}
	changed := false
	err = db.Transaction(func(tx *gorm.DB) error {
		var txErr error
		changed, txErr = backfillPriceVersionFXInTx(tx)
		return txErr
	})
	if err == nil && changed {
		InvalidateCache()
	}
	return err
}

// backfillPriceVersionFXIfWritable preserves lazy backfill on writable handles
// while strictly guaranteeing zero writes (no SQLITE_READONLY) on read-only
// SQLite pools opened with PRAGMA query_only = 1.
func backfillPriceVersionFXIfWritable(db *gorm.DB) error {
	hasUnbackfilled, err := HasUnbackfilledFX(db)
	if err != nil || !hasUnbackfilled {
		return err
	}
	if db.Dialector != nil && db.Dialector.Name() == "sqlite" {
		var queryOnly int
		if qerr := db.Raw("PRAGMA query_only;").Scan(&queryOnly).Error; qerr == nil && queryOnly != 0 {
			return nil
		}
	}
	return BackfillPriceVersionFX(db)
}

func backfillPriceVersionFXInTx(tx *gorm.DB) (bool, error) {
	var versions []models.BillingPriceVersion
	// Literal currency_valid = 1 matches partial index idx_billing_price_versions_unbackfilled_fx.
	if err := tx.Where("fx_snapshot_id IS NULL AND price_micros > 0 AND currency_valid = 1").
		Find(&versions).Error; err != nil {
		return false, fmt.Errorf("list billing versions missing FX snapshots: %w", err)
	}
	if len(versions) == 0 {
		return false, nil
	}
	var fxCache fxSnapshotLookup
	type pendingUpdate struct {
		id         uint64
		snapshotID *uint64
		usdMicros  *int64
	}
	updates := make([]pendingUpdate, 0, len(versions))
	for i := range versions {
		version := versions[i]
		if err := attachPriceVersionFXWithLookup(tx, &fxCache, &version); err != nil {
			return false, fmt.Errorf("backfill billing FX for version %d: %w", version.ID, err)
		}
		if version.FXSnapshotID == nil {
			continue
		}
		updates = append(updates, pendingUpdate{
			id:         version.ID,
			snapshotID: version.FXSnapshotID,
			usdMicros:  version.USDPriceMicros,
		})
	}
	if len(updates) == 0 {
		return false, nil
	}
	for _, item := range updates {
		if err := tx.Model(&models.BillingPriceVersion{}).Where("id = ?", item.id).Updates(map[string]interface{}{
			"fx_snapshot_id":   item.snapshotID,
			"usd_price_micros": item.usdMicros,
		}).Error; err != nil {
			return false, fmt.Errorf("save billing FX for version %d: %w", item.id, err)
		}
	}
	return true, nil
}

func clientAfterBillingUpdate(existing models.Client, updates map[string]interface{}) (models.Client, bool, error) {
	next := existing
	if value, ok := updates["price"]; ok {
		price, err := numericFloat64(value)
		if err != nil {
			return models.Client{}, false, fmt.Errorf("price: %w", err)
		}
		next.Price = price
	}
	if value, ok := updates["billing_cycle"]; ok {
		cycle, err := numericInt(value)
		if err != nil {
			return models.Client{}, false, fmt.Errorf("billing_cycle: %w", err)
		}
		next.BillingCycle = cycle
	}
	if value, ok := updates["currency"]; ok {
		currency, ok := value.(string)
		if !ok {
			return models.Client{}, false, fmt.Errorf("currency must be a string")
		}
		next.Currency = strings.TrimSpace(currency)
	}
	if value, ok := updates["expired_at"]; ok {
		switch typed := value.(type) {
		case nil:
			next.ExpiredAt = nil
		case time.Time:
			t := typed.UTC()
			next.ExpiredAt = &t
		case *time.Time:
			next.ExpiredAt = normalizeOptionalTime(typed)
		default:
			return models.Client{}, false, fmt.Errorf("expired_at has an unsupported value")
		}
	}
	if value, ok := updates["name"].(string); ok {
		next.Name = value
	}
	if value, ok := updates["region"].(string); ok {
		next.Region = value
	}
	if value, ok := updates["group"].(string); ok {
		next.Group = value
	}
	changed := next.Price != existing.Price ||
		next.BillingCycle != existing.BillingCycle ||
		next.Currency != existing.Currency ||
		!optionalTimesEqual(next.ExpiredAt, existing.ExpiredAt)
	return next, changed, nil
}

func numericFloat64(value interface{}) (float64, error) {
	var result float64
	switch typed := value.(type) {
	case float64:
		result = typed
	case float32:
		result = float64(typed)
	case int:
		result = float64(typed)
	case int64:
		result = float64(typed)
	case uint:
		result = float64(typed)
	case uint64:
		result = float64(typed)
	default:
		return 0, fmt.Errorf("must be numeric")
	}
	if math.IsNaN(result) || math.IsInf(result, 0) {
		return 0, fmt.Errorf("must be finite")
	}
	if _, err := MicrosFromFloat(result); err != nil {
		return 0, err
	}
	return result, nil
}

func numericInt(value interface{}) (int, error) {
	floatValue, err := numericFloat64(value)
	if err != nil || math.Trunc(floatValue) != floatValue || floatValue < math.MinInt || floatValue > math.MaxInt {
		return 0, fmt.Errorf("must be an integer")
	}
	return int(floatValue), nil
}

func normalizeOptionalTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	result := value.UTC()
	return &result
}

func optionalTimesEqual(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}
