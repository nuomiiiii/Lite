package accounts

import (
	"sync"
	"time"
)

const (
	loginLimitWindow            = 3 * time.Minute
	loginLimitMaxFailures       = 5
	loginLimitAccountMultiplier = 2
	loginLimitCapacity          = 4096
	loginLimitPruneEveryOps     = 256
	loginLimitPruneMinAge       = time.Minute
	PasskeyThrottleBucket       = "passkey"
	PasskeyOptionsBucket        = "passkey-options"
	PasskeyOptionsMaxRequests   = 20
)

type loginLimitBucket struct {
	windowStart time.Time
	failures    int
}

var (
	loginLimitMu         sync.Mutex
	loginLimitByPair     = make(map[string]loginLimitBucket)
	loginLimitByAccount  = make(map[string]loginLimitBucket)
	scopedLimitByPair    = make(map[string]loginLimitBucket)
	scopedLimitByAccount = make(map[string]loginLimitBucket)
	loginLimitOps        int
	loginLimitLastPrune  time.Time
)

func isPerAccountThrottleKey(username string) bool {
	return username != "" && username != PasskeyThrottleBucket && username != PasskeyOptionsBucket
}

func scopedLimitKey(scope, userUUID string) string {
	return scope + "\x1f" + userUUID
}

// ScopedThrottled checks rate limits for authenticated, UUID-scoped flows
// (sensitive 2FA, OAuth 2FA, passkey confirmation) in maps completely isolated
// from unauthenticated login username attempts.
func ScopedThrottled(clientIP, scope, userUUID string) bool {
	if scope == "" || userUUID == "" {
		return false
	}
	return throttledInMaps(clientIP, scopedLimitKey(scope, userUUID), loginLimitMaxFailures, scopedLimitByPair, scopedLimitByAccount, true)
}

func RecordScopedFailure(clientIP, scope, userUUID string) {
	if scope == "" || userUUID == "" {
		return
	}
	recordFailureInMaps(clientIP, scopedLimitKey(scope, userUUID), scopedLimitByPair, scopedLimitByAccount, true)
}

func ClearScopedFailures(clientIP, scope, userUUID string) {
	if scope == "" || userUUID == "" {
		return
	}
	clearFailuresInMaps(clientIP, scopedLimitKey(scope, userUUID), scopedLimitByPair, scopedLimitByAccount, true)
}

func LoginThrottled(clientIP, username string) bool {
	return loginThrottledAt(clientIP, username, loginLimitMaxFailures)
}

func LoginRequestThrottled(clientIP, username string, max int) bool {
	if max <= 0 {
		max = loginLimitMaxFailures
	}
	return loginThrottledAt(clientIP, username, max)
}

func loginThrottledAt(clientIP, username string, max int) bool {
	if username == "" {
		return false
	}
	return throttledInMaps(clientIP, username, max, loginLimitByPair, loginLimitByAccount, isPerAccountThrottleKey(username))
}

func throttledInMaps(clientIP, subject string, max int, pairMap, acctMap map[string]loginLimitBucket, checkAccount bool) bool {
	loginLimitMu.Lock()
	defer loginLimitMu.Unlock()
	now := time.Now()
	loginLimitOps++
	maybePruneLoginLimitsLocked(now)
	if checkAccount {
		if acctBucket, ok := acctMap[subject]; ok {
			if acctBucket.windowStart.IsZero() || now.Sub(acctBucket.windowStart) > loginLimitWindow {
				delete(acctMap, subject)
			} else if acctBucket.failures >= max*loginLimitAccountMultiplier {
				return true
			}
		}
	}
	if clientIP == "" {
		return false
	}
	key := loginLimitKey(clientIP, subject)
	bucket, ok := pairMap[key]
	if !ok {
		return false
	}
	if bucket.windowStart.IsZero() || now.Sub(bucket.windowStart) > loginLimitWindow {
		delete(pairMap, key)
		return false
	}
	return bucket.failures >= max
}

func RecordLoginFailure(clientIP, username string) {
	if username == "" {
		return
	}
	recordFailureInMaps(clientIP, username, loginLimitByPair, loginLimitByAccount, isPerAccountThrottleKey(username))
}

func RecordLoginRequest(clientIP, username string) {
	RecordLoginFailure(clientIP, username)
}

func recordFailureInMaps(clientIP, subject string, pairMap, acctMap map[string]loginLimitBucket, trackAccount bool) {
	loginLimitMu.Lock()
	defer loginLimitMu.Unlock()
	now := time.Now()
	loginLimitOps++
	if trackAccount {
		acctMap[subject] = bumpLoginBucket(acctMap[subject], now)
		if len(acctMap) > loginLimitCapacity {
			pruneLoginLimitsLocked(now)
			evictAccountLimitsLocked(acctMap)
			loginLimitLastPrune = now
			loginLimitOps = 0
		}
	}
	if clientIP == "" {
		maybePruneLoginLimitsLocked(now)
		return
	}
	key := loginLimitKey(clientIP, subject)
	pairMap[key] = bumpLoginBucket(pairMap[key], now)
	if len(pairMap) > loginLimitCapacity {
		pruneLoginLimitsLocked(now)
		evictPairLimitsLocked(pairMap)
		loginLimitLastPrune = now
		loginLimitOps = 0
		return
	}
	maybePruneLoginLimitsLocked(now)
}

func ClearLoginFailures(clientIP, username string) {
	if username == "" {
		return
	}
	clearFailuresInMaps(clientIP, username, loginLimitByPair, loginLimitByAccount, isPerAccountThrottleKey(username))
}

func clearFailuresInMaps(clientIP, subject string, pairMap, acctMap map[string]loginLimitBucket, clearAccount bool) {
	loginLimitMu.Lock()
	if clientIP != "" {
		delete(pairMap, loginLimitKey(clientIP, subject))
	}
	if clearAccount {
		delete(acctMap, subject)
	}
	loginLimitMu.Unlock()
}

func loginLimitKey(clientIP, username string) string {
	return clientIP + "\x1f" + username
}

func bumpLoginBucket(bucket loginLimitBucket, now time.Time) loginLimitBucket {
	if bucket.windowStart.IsZero() || now.Sub(bucket.windowStart) > loginLimitWindow {
		return loginLimitBucket{windowStart: now, failures: 1}
	}
	bucket.failures++
	return bucket
}

func maybePruneLoginLimitsLocked(now time.Time) {
	if loginLimitLastPrune.IsZero() {
		loginLimitLastPrune = now
		if loginLimitOps < loginLimitPruneEveryOps {
			return
		}
	} else if loginLimitOps < loginLimitPruneEveryOps && now.Sub(loginLimitLastPrune) < loginLimitPruneMinAge {
		return
	}
	pruneLoginLimitsLocked(now)
	loginLimitLastPrune = now
	loginLimitOps = 0
}

func pruneLoginLimitsLocked(now time.Time) {
	for _, m := range []map[string]loginLimitBucket{
		loginLimitByPair,
		loginLimitByAccount,
		scopedLimitByPair,
		scopedLimitByAccount,
	} {
		for key, bucket := range m {
			if bucket.windowStart.IsZero() || now.Sub(bucket.windowStart) > loginLimitWindow {
				delete(m, key)
			}
		}
	}
}

func evictPairLimitsLocked(pairMap map[string]loginLimitBucket) {
	for len(pairMap) > loginLimitCapacity {
		var oldestKey string
		var oldest time.Time
		for key, bucket := range pairMap {
			if oldestKey == "" || bucket.windowStart.Before(oldest) {
				oldestKey = key
				oldest = bucket.windowStart
			}
		}
		delete(pairMap, oldestKey)
	}
}

func evictAccountLimitsLocked(acctMap map[string]loginLimitBucket) {
	for len(acctMap) > loginLimitCapacity {
		var victimKey string
		var victim loginLimitBucket
		for key, bucket := range acctMap {
			if victimKey == "" ||
				bucket.failures < victim.failures ||
				(bucket.failures == victim.failures && bucket.windowStart.Before(victim.windowStart)) {
				victimKey = key
				victim = bucket
			}
		}
		delete(acctMap, victimKey)
	}
}

func ResetLoginLimitsForTest() {
	loginLimitMu.Lock()
	loginLimitByPair = make(map[string]loginLimitBucket)
	loginLimitByAccount = make(map[string]loginLimitBucket)
	scopedLimitByPair = make(map[string]loginLimitBucket)
	scopedLimitByAccount = make(map[string]loginLimitBucket)
	loginLimitOps = 0
	loginLimitLastPrune = time.Time{}
	loginLimitMu.Unlock()
}

func LoginLimitSizeForTest() int {
	loginLimitMu.Lock()
	defer loginLimitMu.Unlock()
	return len(loginLimitByPair)
}

func ExpireLoginLimitsForTest(age time.Duration) {
	loginLimitMu.Lock()
	defer loginLimitMu.Unlock()
	cutoff := time.Now().Add(-age)
	for _, m := range []map[string]loginLimitBucket{
		loginLimitByPair,
		loginLimitByAccount,
		scopedLimitByPair,
		scopedLimitByAccount,
	} {
		for key, bucket := range m {
			bucket.windowStart = cutoff
			m[key] = bucket
		}
	}
}
