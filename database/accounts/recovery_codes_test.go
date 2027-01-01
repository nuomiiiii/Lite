package accounts

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/pquerna/otp/totp"
)

func TestTwoFactorRecoveryCodesLifecycle(t *testing.T) {
	db := dbcore.GetDBInstance()
	user := models.User{
		UUID:     uuid.NewString(),
		Username: "rec-" + uuid.NewString()[:8],
		Passwd:   "unused",
	}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Where("uuid = ?", user.UUID).Delete(&models.User{}).Error })

	secret, _, err := Generate2Fa()
	if err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	codes, err := Enable2FaWithRecoveryCodes(user.UUID, secret, code)
	if err != nil {
		t.Fatalf("Enable2FaWithRecoveryCodes: %v", err)
	}
	if len(codes) != TwoFactorRecoveryCodeCount {
		t.Fatalf("recovery code count = %d, want %d", len(codes), TwoFactorRecoveryCodeCount)
	}

	remaining, enabled, err := CountTwoFactorRecoveryCodes(user.UUID)
	if err != nil || !enabled || remaining != TwoFactorRecoveryCodeCount {
		t.Fatalf("CountTwoFactorRecoveryCodes = (%d, %v, %v)", remaining, enabled, err)
	}

	// Verify2Fa accepts a one-time recovery code (case/hyphen insensitive).
	ok, err := Verify2Fa(user.UUID, " "+codes[0]+" ")
	if err != nil || !ok {
		t.Fatalf("Verify2Fa with recovery code = (%v, %v), want (true, nil)", ok, err)
	}

	// Reusing the same recovery code must fail.
	ok, err = Verify2Fa(user.UUID, codes[0])
	if err != nil || ok {
		t.Fatalf("replayed recovery code = (%v, %v), want (false, nil)", ok, err)
	}

	remaining, enabled, err = CountTwoFactorRecoveryCodes(user.UUID)
	if err != nil || !enabled || remaining != TwoFactorRecoveryCodeCount-1 {
		t.Fatalf("remaining after consume = (%d, %v, %v)", remaining, enabled, err)
	}

	// Regenerating replaces all existing codes.
	nextCodes, err := RegenerateTwoFactorRecoveryCodes(user.UUID)
	if err != nil || len(nextCodes) != TwoFactorRecoveryCodeCount {
		t.Fatalf("RegenerateTwoFactorRecoveryCodes = (%d, %v)", len(nextCodes), err)
	}
	ok, err = Verify2Fa(user.UUID, codes[1])
	if err != nil || ok {
		t.Fatalf("old recovery code after regenerate = (%v, %v), want (false, nil)", ok, err)
	}
	ok, err = Verify2Fa(user.UUID, nextCodes[0])
	if err != nil || !ok {
		t.Fatalf("new recovery code after regenerate = (%v, %v), want (true, nil)", ok, err)
	}

	// Disabling 2FA clears all recovery codes.
	if err := Disable2Fa(user.UUID); err != nil {
		t.Fatal(err)
	}
	remaining, enabled, err = CountTwoFactorRecoveryCodes(user.UUID)
	if err != nil || enabled || remaining != 0 {
		t.Fatalf("after Disable2Fa = (%d, %v, %v)", remaining, enabled, err)
	}
}
