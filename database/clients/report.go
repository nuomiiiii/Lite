package clients

import (
	"fmt"
	"math"
	"time"

	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	"gorm.io/gorm"
)

func GetClientUUIDByToken(token string) (clientUUID string, err error) {
	return getClientUUIDByToken(dbcore.GetDBInstance(), token, time.Now().UTC())
}

func getClientUUIDByToken(db *gorm.DB, token string, now time.Time) (clientUUID string, err error) {
	if token == "" {
		return "", gorm.ErrRecordNotFound
	}
	if cachedUUID, ok := tokenUUIDCache.get(db, token, now); ok {
		return cachedUUID, nil
	}
	gen := tokenUUIDCache.generation(db)
	var client models.Client
	err = db.Where(
		"token = ? OR (previous_token = ? AND previous_token_expires_at > ?)",
		token, token, now,
	).First(&client).Error
	if err != nil {
		return "", err
	}
	if client.Token == token {
		if client.PreviousToken != "" {
			if err := db.Model(&models.Client{}).
				Where("uuid = ? AND token = ?", client.UUID, token).
				Updates(map[string]interface{}{"previous_token": "", "previous_token_expires_at": nil}).Error; err != nil {
				return "", err
			}
			invalidateClientListCache()
		} else {
			tokenUUIDCache.set(db, gen, token, client.UUID, now)
		}
	}
	return client.UUID, nil
}

// 检查数据防止异常数据导致数据库损坏
func ReportVerify(report v2.Report) error {
	// 防止输入不合理范围或 NaN/Inf 导致数据库/rollup 溢出
	if math.IsNaN(report.CPU.Usage) || math.IsInf(report.CPU.Usage, 0) || report.CPU.Usage < 0 || report.CPU.Usage > 100 {
		return fmt.Errorf("CPU.Usage must be between 0 and 100")
	}

	if math.IsNaN(report.Load.Load1) || math.IsInf(report.Load.Load1, 0) || report.Load.Load1 < 0 || report.Load.Load1 > 1000 {
		return fmt.Errorf("Load.Load1 must be between 0 and 1000, got %.2f", report.Load.Load1)
	}

	checkFloat64 := func(name string, val float64) error {
		if val > math.MaxFloat64-1 || val < -math.MaxFloat64+1 {
			return fmt.Errorf("%s value exceeds float64 range: %g", name, val)
		}
		return nil
	}

	// [float64] 防止数据溢出
	if err := checkFloat64("CPU.Usage", report.CPU.Usage); err != nil {
		return err
	}
	if err := checkFloat64("Load.Load1", report.Load.Load1); err != nil {
		return err
	}

	checkInt64 := func(name string, val int64) error {
		if val < 0 {
			return fmt.Errorf("%s must be non-negative, got %d", name, val)
		}
		if val > math.MaxInt64-1 {
			return fmt.Errorf("%s exceeds int64 max limit: %d", name, val)
		}
		return nil
	}

	// [int64] 防止数据溢出
	// Ram 验证
	if err := checkInt64("Ram.Used", report.Ram.Used); err != nil {
		return err
	}
	if err := checkInt64("Ram.Total", report.Ram.Total); err != nil {
		return err
	}
	// Swap 验证
	if err := checkInt64("Swap.Used", report.Swap.Used); err != nil {
		return err
	}
	if err := checkInt64("Swap.Total", report.Swap.Total); err != nil {
		return err
	}
	// Disk 验证
	if err := checkInt64("Disk.Used", report.Disk.Used); err != nil {
		return err
	}
	if err := checkInt64("Disk.Total", report.Disk.Total); err != nil {
		return err
	}
	// Network 验证
	if err := checkInt64("Network.Up", report.Network.Up); err != nil {
		return err
	}
	if err := checkInt64("Network.Down", report.Network.Down); err != nil {
		return err
	}
	if err := checkInt64("Network.TotalUp", report.Network.TotalUp); err != nil {
		return err
	}
	if err := checkInt64("Network.TotalDown", report.Network.TotalDown); err != nil {
		return err
	}
	// 拒绝所有负数Int
	if report.Process < 0 {
		return fmt.Errorf("Process must be non-negative: %d", report.Process)
	}
	if report.Connections.TCP < 0 {
		return fmt.Errorf("Connections.TCP must be non-negative: %d", report.Connections.TCP)
	}
	if report.Connections.UDP < 0 {
		return fmt.Errorf("Connections.UDP must be non-negative: %d", report.Connections.UDP)
	}
	if report.GPU != nil {
		if math.IsNaN(report.GPU.AverageUsage) || math.IsInf(report.GPU.AverageUsage, 0) || report.GPU.AverageUsage < 0 || report.GPU.AverageUsage > 100 {
			return fmt.Errorf("GPU.AverageUsage out of range")
		}
		if len(report.GPU.DetailedInfo) > 32 {
			return fmt.Errorf("GPU.DetailedInfo exceeds max limit (32): %d", len(report.GPU.DetailedInfo))
		}
		for i, gpu := range report.GPU.DetailedInfo {
			if len(gpu.Name) > 128 {
				return fmt.Errorf("GPU[%d].Name exceeds max length", i)
			}
			if math.IsNaN(gpu.Utilization) || math.IsInf(gpu.Utilization, 0) || gpu.Utilization < 0 || gpu.Utilization > 100 {
				return fmt.Errorf("GPU[%d].Utilization out of range", i)
			}
			if gpu.Temperature < -100 || gpu.Temperature > 1000 {
				return fmt.Errorf("GPU[%d].Temperature out of range", i)
			}
			if gpu.MemoryTotal < 0 || gpu.MemoryUsed < 0 {
				return fmt.Errorf("GPU[%d] memory must be non-negative", i)
			}
		}
	}
	return nil
}
