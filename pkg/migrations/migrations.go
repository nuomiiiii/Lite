package migrations

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	appconfig "github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/pkg/trafficreset"
	"gorm.io/gorm"
)

var trafficResetDayTagPattern = regexp.MustCompile(`(?i)<\s*TRD\s*:\s*(\d{1,2})\s*>`)

type Context struct {
	DB *gorm.DB
}

// Run executes one-shot startup migrations before current runtime paths are used.
func Run(ctx Context) error {
	db := ctx.DB
	if db == nil {
		return fmt.Errorf("migration database is nil")
	}

	if err := migrateLegacyTimestampColumns(db); err != nil {
		return err
	}
	if err := migrateDeprecatedMetricRetentionConfig(db); err != nil {
		return err
	}
	if err := migrateRemovedCompatibilityConfig(db); err != nil {
		return err
	}
	if err := markTimestampMigrationDone(db); err != nil {
		return fmt.Errorf("mark UTC timestamp migration done: %w", err)
	}

	return nil
}

// MigrateLegacyCustomTrafficCycleKeys remaps current-cycle YYYY-MM-DD keys for
// custom reset clocks onto RFC3339 cycle identities after AutoMigrate.
func MigrateLegacyCustomTrafficCycleKeys(db *gorm.DB, now time.Time) error {
	if db == nil {
		return fmt.Errorf("migration database is nil")
	}
	if !db.Migrator().HasTable(&models.Client{}) {
		return nil
	}
	var clients []models.Client
	if err := db.Select(
		"uuid", "traffic_reset_day", "traffic_reset_time", "traffic_reset_timezone", "traffic_reset_cycle",
	).Find(&clients).Error; err != nil {
		return fmt.Errorf("list clients for custom cycle-key migration: %w", err)
	}
	hasAdjustments := db.Migrator().HasTable(&models.TrafficCalibrationAdjustment{})
	for _, client := range clients {
		civil, next, ok := trafficreset.LegacyCustomCycleKeys(
			client.TrafficResetDay, client.TrafficResetTime, client.TrafficResetTimezone, now,
		)
		if !ok {
			continue
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			if strings.TrimSpace(client.TrafficResetCycle) == civil {
				if err := tx.Model(&models.Client{}).
					Where("uuid = ? AND traffic_reset_cycle = ?", client.UUID, civil).
					Update("traffic_reset_cycle", next).Error; err != nil {
					return fmt.Errorf("remap traffic reset cycle for client %s: %w", client.UUID, err)
				}
			}
			if !hasAdjustments {
				return nil
			}
			if err := tx.Model(&models.TrafficCalibrationAdjustment{}).
				Where("client = ? AND cycle = ?", client.UUID, civil).
				Update("cycle", next).Error; err != nil {
				return fmt.Errorf("remap traffic calibrations for client %s: %w", client.UUID, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func migrateDeprecatedMetricRetentionConfig(db *gorm.DB) error {
	if !db.Migrator().HasTable(&appconfig.ConfigItem{}) {
		return nil
	}
	return db.Delete(&appconfig.ConfigItem{}, "key = ?", "metric_retention_days").Error
}

func migrateRemovedCompatibilityConfig(db *gorm.DB) error {
	if !db.Migrator().HasTable(&appconfig.ConfigItem{}) {
		return nil
	}
	return db.Delete(&appconfig.ConfigItem{}, "key IN ?", []string{
		"nezha_compat_enabled",
		"nezha_compat_listen",
	}).Error
}

// MigrateTrafficResetDayFromTags adopts the legacy <TRD:n> convention without
// removing or rewriting tags. Explicitly managed values are never overwritten.
func MigrateTrafficResetDayFromTags(db *gorm.DB) error {
	var clients []models.Client
	if err := db.Select("uuid", "tags", "traffic_reset_day").
		Where("traffic_reset_day IS NULL AND tags <> ''").
		Find(&clients).Error; err != nil {
		return err
	}
	for _, client := range clients {
		match := trafficResetDayTagPattern.FindStringSubmatch(client.Tags)
		if len(match) != 2 {
			continue
		}
		day, err := strconv.Atoi(match[1])
		if err != nil || day < 1 || day > 31 {
			continue
		}
		if err := db.Model(&models.Client{}).
			Where("uuid = ? AND traffic_reset_day IS NULL", client.UUID).
			UpdateColumn("traffic_reset_day", day).Error; err != nil {
			return fmt.Errorf("migrate traffic reset day for client %s: %w", client.UUID, err)
		}
	}
	return nil
}
