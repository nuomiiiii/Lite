package accounts

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nuomiiiii/lite/database/auditlog"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/utils/instancekey"
	"gorm.io/gorm"
)

const (
	TwoFactorRecoveryCodeCount = 8
	// 32-character unambiguous Base32 alphabet (divides 256 evenly: zero modulo bias).
	recoveryCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	recoveryCodeLength   = 8
)

var ErrTwoFactorNotEnabled = errors.New("2FA is not enabled")

func normalizeRecoveryCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func formatRecoveryCode(normalized string) string {
	if len(normalized) != recoveryCodeLength {
		return normalized
	}
	return normalized[:4] + "-" + normalized[4:]
}

func generateRandomRecoveryCode() (string, error) {
	buf := make([]byte, recoveryCodeLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(recoveryCodeLength)
	for _, v := range buf {
		b.WriteByte(recoveryCodeAlphabet[int(v)%len(recoveryCodeAlphabet)])
	}
	return formatRecoveryCode(b.String()), nil
}

func hashRecoveryCodeWithKey(key []byte, userUUID, normalized string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("2fa-recovery:" + userUUID + ":" + normalized))
	return hex.EncodeToString(mac.Sum(nil))
}

func hashRecoveryCodeForCreate(userUUID, normalized string) (string, error) {
	key, err := instancekey.LoadOrCreate()
	if err != nil {
		return "", err
	}
	return hashRecoveryCodeWithKey(key, userUUID, normalized), nil
}

func hashRecoveryCodeForVerify(userUUID, normalized string) (string, error) {
	key, err := instancekey.Load()
	if err != nil {
		return "", err
	}
	return hashRecoveryCodeWithKey(key, userUUID, normalized), nil
}

func buildRecoveryCodeSet(userUUID string) ([]string, string, error) {
	plain := make([]string, 0, TwoFactorRecoveryCodeCount)
	hashes := make([]string, 0, TwoFactorRecoveryCodeCount)
	seen := make(map[string]struct{}, TwoFactorRecoveryCodeCount)
	for len(plain) < TwoFactorRecoveryCodeCount {
		code, err := generateRandomRecoveryCode()
		if err != nil {
			return nil, "", err
		}
		norm := normalizeRecoveryCode(code)
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		digest, err := hashRecoveryCodeForCreate(userUUID, norm)
		if err != nil {
			return nil, "", err
		}
		plain = append(plain, code)
		hashes = append(hashes, digest)
	}
	encoded, err := json.Marshal(hashes)
	if err != nil {
		return nil, "", err
	}
	return plain, string(encoded), nil
}

func parseRecoveryCodeHashes(stored string) []string {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return nil
	}
	var hashes []string
	if err := json.Unmarshal([]byte(stored), &hashes); err != nil {
		return nil
	}
	out := make([]string, 0, len(hashes))
	for _, h := range hashes {
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}

// CountTwoFactorRecoveryCodes returns the number of unused recovery codes for a user.
func CountTwoFactorRecoveryCodes(uuid string) (int, bool, error) {
	db := dbcore.GetDBInstance()
	var user models.User
	if err := db.Where("uuid = ?", uuid).First(&user).Error; err != nil {
		return 0, false, err
	}
	if user.TwoFactor == "" {
		return 0, false, nil
	}
	return len(parseRecoveryCodeHashes(user.TwoFactorRecoveryCodes)), true, nil
}

// RegenerateTwoFactorRecoveryCodes replaces a user's recovery codes and returns
// the newly issued plaintext codes once.
func RegenerateTwoFactorRecoveryCodes(uuid string) ([]string, error) {
	db := dbcore.GetDBInstance()
	var user models.User
	if err := db.Where("uuid = ?", uuid).First(&user).Error; err != nil {
		return nil, err
	}
	if user.TwoFactor == "" {
		return nil, ErrTwoFactorNotEnabled
	}
	codes, encoded, err := buildRecoveryCodeSet(uuid)
	if err != nil {
		return nil, err
	}
	res := db.Model(&models.User{}).Where("uuid = ? AND two_factor <> ''", uuid).
		Update("two_factor_recovery_codes", encoded)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, ErrTwoFactorNotEnabled
	}
	notifyUserSecurityChanged(uuid)
	return codes, nil
}

func consumeRecoveryCode(uuid, rawCode, clientIP string) (bool, error) {
	normalized := normalizeRecoveryCode(rawCode)
	if len(normalized) != recoveryCodeLength {
		return false, nil
	}
	candidate, err := hashRecoveryCodeForVerify(uuid, normalized)
	if err != nil {
		return false, fmt.Errorf("hash recovery code: %w", err)
	}

	matched := false
	remainingCount := 0
	db := dbcore.GetDBInstance()
	err = db.Transaction(func(tx *gorm.DB) error {
		var user models.User
		if err := tx.Where("uuid = ?", uuid).First(&user).Error; err != nil {
			return err
		}
		if user.TwoFactor == "" {
			return nil
		}
		hashes := parseRecoveryCodeHashes(user.TwoFactorRecoveryCodes)
		if len(hashes) == 0 {
			return nil
		}
		remaining := make([]string, 0, len(hashes))
		foundIdx := -1
		for i, stored := range hashes {
			if foundIdx == -1 && len(stored) == len(candidate) && subtle.ConstantTimeCompare([]byte(stored), []byte(candidate)) == 1 {
				foundIdx = i
				continue
			}
			remaining = append(remaining, stored)
		}
		if foundIdx == -1 {
			return nil
		}
		encoded, err := json.Marshal(remaining)
		if err != nil {
			return err
		}
		res := tx.Model(&models.User{}).
			Where("uuid = ? AND two_factor_recovery_codes = ?", uuid, user.TwoFactorRecoveryCodes).
			Update("two_factor_recovery_codes", string(encoded))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 1 {
			matched = true
			remainingCount = len(remaining)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if matched {
		InvalidateUserCache(uuid)
		auditlog.Event(clientIP, uuid, "warn", "audit.2fa_recovery_used", map[string]string{
			"remaining": strconv.Itoa(remainingCount),
		})
	}
	return matched, nil
}
