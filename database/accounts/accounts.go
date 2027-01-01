package accounts

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"gorm.io/gorm"
)

var (
	userSecurityMu        sync.Mutex
	userSecurityListeners []func(string)
	securityEpochMu       sync.Mutex
	securityEpoch         = map[string]uint64{}
)

// UserSecurityEpoch increases once per password or two-factor change, before
// those listeners run. A save can capture the value and refuse to leave an
// enabled task when the value moves.
func UserSecurityEpoch(userUUID string) uint64 {
	securityEpochMu.Lock()
	defer securityEpochMu.Unlock()
	return securityEpoch[userUUID]
}

func bumpUserSecurityEpoch(userUUID string) {
	securityEpochMu.Lock()
	securityEpoch[userUUID]++
	securityEpochMu.Unlock()
}

// AdvanceUserSecurityEpochForTest moves one user's credential generation
// without running security listeners.
func AdvanceUserSecurityEpochForTest(userUUID string) {
	bumpUserSecurityEpoch(userUUID)
}

// AddUserSecurityListener registers a password/2FA change handler. Listeners
// run in registration order; a later module cannot replace an earlier one.
func AddUserSecurityListener(fn func(string)) {
	if fn == nil {
		return
	}
	userSecurityMu.Lock()
	userSecurityListeners = append(userSecurityListeners, fn)
	userSecurityMu.Unlock()
}

func notifyUserSecurityChanged(uuid string) {
	invalidateAllAuthCache()
	bumpUserSecurityEpoch(uuid)
	userSecurityMu.Lock()
	listeners := append([]func(string){}, userSecurityListeners...)
	userSecurityMu.Unlock()
	for _, fn := range listeners {
		fn(uuid)
	}
}

var allowedPreferenceLanguages = map[string]struct{}{
	"en-US": {},
	"zh-CN": {},
	"zh-TW": {},
	"ja-JP": {},
	"id-ID": {},
}

var allowedPreferenceColors = map[string]struct{}{
	"gray": {}, "gold": {}, "bronze": {}, "brown": {}, "yellow": {}, "amber": {},
	"orange": {}, "tomato": {}, "red": {}, "ruby": {}, "crimson": {}, "pink": {},
	"plum": {}, "purple": {}, "violet": {}, "iris": {}, "indigo": {}, "blue": {},
	"cyan": {}, "teal": {}, "jade": {}, "green": {}, "grass": {}, "lime": {},
	"mint": {}, "sky": {},
}

// CheckPassword 检查密码是否正确
//
// 如果密码正确，返回用户的 UUID 和 true；否则返回空字符串和 false。
// 登录接口请使用 AuthenticatePassword，以便区分密码错误与系统繁忙。
func CheckPassword(username, passwd string) (uuid string, success bool) {
	uuid, err := AuthenticatePassword(username, passwd, "")
	return uuid, err == nil
}

func AuthenticatePassword(username, passwd, clientIP string) (uuid string, err error) {
	if LoginThrottled(clientIP, username) {
		return "", ErrPasswordBusy
	}
	db := dbcore.GetDBInstance()
	var user models.User
	result := db.Where("username = ?", username).First(&user)
	if result.Error != nil {
		RecordLoginFailure(clientIP, username)
		return "", ErrPasswordInvalid
	}
	ok, verifyErr := verifyPasswordLimited(passwd, user.Passwd)
	if verifyErr != nil {
		return "", verifyErr
	}
	if !ok {
		RecordLoginFailure(clientIP, username)
		return "", ErrPasswordInvalid
	}
	maybeUpgradeLegacyPassword(user.UUID, passwd, user.Passwd)
	return user.UUID, nil
}

func maybeUpgradeLegacyPassword(uuid, passwd, encoded string) {
	if !isLegacyPasswordHash(encoded) {
		return
	}
	hashed, err := hashPasswd(passwd)
	if err != nil {
		return
	}
	_ = dbcore.GetDBInstance().Model(&models.User{}).Where("uuid = ?", uuid).Update("passwd", hashed).Error
	InvalidateUserCache(uuid)
}

func VerifyPasswordForUUID(uuid, passwd string) error {
	if uuid == "" || passwd == "" {
		return ErrPasswordInvalid
	}
	user, err := GetUserByUUID(uuid)
	if err != nil || user.Passwd == "" {
		return ErrPasswordInvalid
	}
	ok, verifyErr := verifyPasswordLimited(passwd, user.Passwd)
	if verifyErr != nil {
		return verifyErr
	}
	if !ok {
		return ErrPasswordInvalid
	}
	maybeUpgradeLegacyPassword(uuid, passwd, user.Passwd)
	return nil
}

// ForceResetPassword 强制重置用户密码
func ForceResetPassword(username, passwd string) (err error) {
	hashed, err := hashPasswd(passwd)
	if err != nil {
		return err
	}
	ownerUUID, err := forceResetPasswordWithDB(dbcore.GetDBInstance(), username, hashed)
	if err != nil {
		return err
	}
	notifyUserSecurityChanged(ownerUUID)
	return nil
}

// hashPasswd 对密码进行加盐哈希

func CreateAccountWithDB(db *gorm.DB, username, passwd string) (user models.User, err error) {
	hashedPassword, err := hashPasswd(passwd)
	if err != nil {
		return models.User{}, err
	}
	user = models.User{
		UUID:     uuid.New().String(),
		Username: username,
		Passwd:   hashedPassword,
	}
	err = db.Create(&user).Error
	if err != nil {
		return models.User{}, err
	}
	return user, nil
}

func DeleteAccountByUsernameWithDB(db *gorm.DB, username string) (err error) {
	err = db.Where("username = ?", username).Delete(&models.User{}).Error
	invalidateAllAuthCache()
	if err != nil {
		return err
	}
	return nil
}

func GetUserByUUID(uuid string) (user models.User, err error) {
	writeDB := dbcore.GetDBInstance()
	now := time.Now().UTC()
	if cached, ok := authCache.getUser(writeDB, uuid, now); ok {
		return cached, nil
	}
	gen := authCache.generation(writeDB)
	db := dbcore.GetReadDBInstance()
	err = db.Where("uuid = ?", uuid).First(&user).Error
	if err != nil {
		return models.User{}, err
	}
	authCache.setUser(writeDB, gen, uuid, user, now)
	return user, nil
}

// 通过 SSO 信息获取用户
func GetUserBySSO(ssoID string) (user models.User, err error) {
	db := dbcore.GetDBInstance()

	// 首先尝试查找已存在的用户
	err = db.Where("sso_id = ?", ssoID).First(&user).Error
	if err == nil {
		return user, nil
	}

	// 如果找不到用户，返回明确的错误信息
	return models.User{}, fmt.Errorf("用户不存在：%s", ssoID)
}

// BindExternalAccountIfUnbound atomically binds ssoID only when the user has
// no existing external account, closing concurrent-bind overwrite races.
func BindExternalAccountIfUnbound(uuid, ssoID string) error {
	db := dbcore.GetDBInstance()
	res := db.Model(&models.User{}).
		Where("uuid = ? AND (sso_id = '' OR sso_id IS NULL)", uuid).
		Update("sso_id", ssoID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errors.New("external account is already bound")
	}
	InvalidateUserCache(uuid)
	return nil
}

func UnbindExternalAccount(uuid string) error {
	db := dbcore.GetDBInstance()
	err := db.Model(&models.User{}).Where("uuid = ?", uuid).Update("sso_id", "").Error
	if err != nil {
		return err
	}
	InvalidateUserCache(uuid)
	return nil
}

func UpdateUser(uuid string, name, password, sso_type *string) error {
	db := dbcore.GetDBInstance()
	// Check if user exists
	var existingUser models.User
	result := db.Where("uuid = ?", uuid).First(&existingUser)
	if result.Error != nil {
		return fmt.Errorf("user not found: %s", uuid)
	}
	updates := make(map[string]interface{})
	if name != nil {
		updates["username"] = *name
	}
	if password != nil {
		hashed, hashErr := hashPasswd(*password)
		if hashErr != nil {
			return hashErr
		}
		updates["passwd"] = hashed
	}
	if sso_type != nil {
		updates["sso_type"] = *sso_type
	}
	updates["updated_at"] = time.Now().UTC()
	err := db.Model(&models.User{}).Where("uuid = ?", uuid).Updates(updates).Error
	if err != nil {
		return err
	}
	InvalidateUserCache(uuid)
	if password != nil {
		DeleteAllSessions()
		notifyUserSecurityChanged(uuid)
	}
	return nil
}

// UpdateUserPreferences updates only the UI preferences owned by one account.
func UpdateUserPreferences(uuid string, language, color *string) error {
	return UpdateUserPreferencesWithDB(dbcore.GetDBInstance(), uuid, language, color)
}

func UpdateUserPreferencesWithDB(db *gorm.DB, uuid string, language, color *string) error {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return fmt.Errorf("user UUID is required")
	}

	updates := make(map[string]interface{}, 3)
	if language != nil {
		normalized := strings.TrimSpace(*language)
		if _, ok := allowedPreferenceLanguages[normalized]; !ok {
			return fmt.Errorf("unsupported language preference")
		}
		updates["language"] = normalized
	}
	if color != nil {
		normalized := strings.TrimSpace(*color)
		if _, ok := allowedPreferenceColors[normalized]; !ok {
			return fmt.Errorf("unsupported color preference")
		}
		updates["color"] = normalized
	}
	if len(updates) == 0 {
		return fmt.Errorf("at least one preference is required")
	}
	updates["updated_at"] = time.Now().UTC()

	result := db.Model(&models.User{}).Where("uuid = ?", uuid).Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("user not found: %s", uuid)
	}
	InvalidateUserCache(uuid)
	return nil
}
