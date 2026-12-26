package config

import (
	"sync"
	"testing"
)

func TestVisibilityLegacyDefaultsAndInvalidValues(t *testing.T) {
	db := openConfigTestDB(t, t.Name())
	v := EffectiveVisibility(false)
	if !v.Hardware || v.IP || !v.Load || !v.ReturnRoute || !v.Bandwidth || !v.Traffic || !v.Price || !v.Expiry {
		t.Fatalf("legacy defaults: %+v", v)
	}
	if err := db.Create(&ConfigItem{Key: "guest_show_load", Value: "invalid"}).Error; err != nil {
		t.Fatal(err)
	}
	InvalidateCache()
	if err := SetMany(map[string]any{"guest_show_hardware": "true", "guest_show_expiry": nil, SendIpAddrToGuestKey: true}); err != nil {
		t.Fatal(err)
	}
	v = EffectiveVisibility(false)
	if v.Load || v.Hardware || v.Expiry || !v.IP || !v.Price {
		t.Fatalf("invalid settings must be denied independently: %+v", v)
	}
	admin := EffectiveVisibility(true)
	if !admin.Hardware || !admin.Load || !admin.Expiry || !admin.IP {
		t.Fatalf("admin was restricted: %+v", admin)
	}
}

func TestVisibilityReadsOneSnapshot(t *testing.T) {
	openConfigTestDB(t, t.Name())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 30 {
			if err := SetMany(map[string]any{"guest_show_price": i%2 == 0, "guest_show_expiry": i%2 == 0}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 200 {
		v := EffectiveVisibility(false)
		if v.Price != v.Expiry {
			t.Errorf("mixed settings snapshots: %+v", v)
			break
		}
	}
	wg.Wait()
}
