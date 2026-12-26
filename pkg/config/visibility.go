package config

import "strings"

// Visibility is an immutable per-response snapshot. Sharing a private site
// grants access to the site, never to the administrator's fields.
type Visibility struct {
	Hardware    bool `json:"hardware"`
	IP          bool `json:"ip"`
	Load        bool `json:"load"`
	ReturnRoute bool `json:"return_route"`
	Bandwidth   bool `json:"bandwidth"`
	Traffic     bool `json:"traffic"`
	Price       bool `json:"price"`
	Expiry      bool `json:"expiry"`
}

func (v *Visibility) fields() map[string]*bool {
	return map[string]*bool{
		"guest_show_hardware": &v.Hardware, SendIpAddrToGuestKey: &v.IP,
		"guest_show_load": &v.Load, "guest_show_return_route": &v.ReturnRoute,
		"guest_show_bandwidth": &v.Bandwidth, "guest_show_traffic": &v.Traffic,
		"guest_show_price": &v.Price, "guest_show_expiry": &v.Expiry,
	}
}

func IsVisibilitySetting(key string) bool {
	_, ok := (&Visibility{}).fields()[key]
	return ok
}

func (v Visibility) ApplySettings(settings map[string]any) {
	for key, flag := range v.fields() {
		settings[key] = *flag
	}
}

func EffectiveVisibility(admin bool) Visibility {
	v := Visibility{}
	fields := v.fields()
	if admin {
		for _, flag := range fields {
			*flag = true
		}
		return v
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	// Read the same cache snapshot as GetMany. Distinguish a missing key
	// (legacy defaults) from malformed persisted JSON (deny).
	raw, _, _, err := getCachedManyRaw(keys)
	if err != nil {
		return v
	}
	for key, flag := range fields {
		value, ok := raw[key]
		*flag = (!ok && key != SendIpAddrToGuestKey) || strings.TrimSpace(value) == "true"
	}
	return v
}
