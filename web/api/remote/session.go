package remote

import (
	"crypto/subtle"
	"errors"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/metricstore"
	"github.com/nuomiiiii/lite/pkg/config"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"github.com/nuomiiiii/lite/web/remotectl"
)

const (
	pendingSessionTTL         = 45 * time.Second
	remoteIdleTimeout         = 30 * time.Minute
	remotePingInterval        = 15 * time.Second
	remotePingWriteTimeout    = 5 * time.Second
	remoteMaxDuration         = 6 * time.Hour
	remoteReadLimit           = 2 << 20
	maxRemoteSessions         = 64
	maxRemoteSessionsPerLogin = 16
)

type remoteSession struct {
	mu                 sync.Mutex
	agentWriteMu       sync.Mutex
	forwardOnce        sync.Once
	ID                 string
	UUID          string
	UserUUID      string
	LoginSession  string
	RequesterIP   string
	BrowserTicket string
	AgentTicket   string
	StartDir      string
	Browser       *websocket.Conn
	Agent         *websocket.Conn
	CreatedAt          time.Time
	ExpiresAt          time.Time
	StartedAt          time.Time
	LastActivity       time.Time
	lastBrowserTraffic time.Time
	lastAgentTraffic   time.Time
	closed             bool
	mcp                bool
	leaseID            string
	mcpOut             []byte
	mcpBase            int
	mcpClosed          bool
}

var (
	errRemoteSessionLimit = errors.New("too many active remote sessions")
	errLoginSessionLimit  = errors.New("too many remote sessions for this login")
)

func init() {
	remotectl.CloseLoginSessions = CloseLoginSessions
	remotectl.CloseUserSessions = CloseUserSessions
	remotectl.CloseAllSessions = CloseAllRemoteSessions
}

func (session *remoteSession) attachBrowser(ticket string, connection *websocket.Conn, now time.Time) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	valid := !session.closed && session.Browser == nil && now.Before(session.ExpiresAt) &&
		ticketsEqual(session.BrowserTicket, ticket)
	if valid {
		session.BrowserTicket = ""
		session.Browser = connection
		session.LastActivity = now
	}
	return valid
}

func (session *remoteSession) canAttachAgent(clientUUID, ticket string, now time.Time) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return !session.closed && session.UUID == clientUUID && (session.Browser != nil || session.mcp) &&
		session.Agent == nil && now.Before(session.ExpiresAt) && ticketsEqual(session.AgentTicket, ticket)
}

func (session *remoteSession) attachAgent(clientUUID, ticket string, connection *websocket.Conn, now time.Time) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	valid := !session.closed && session.UUID == clientUUID && (session.Browser != nil || session.mcp) &&
		session.Agent == nil && now.Before(session.ExpiresAt) && ticketsEqual(session.AgentTicket, ticket)
	if valid {
		session.AgentTicket = ""
		session.Agent = connection
		session.StartedAt = now
		session.LastActivity = now
	}
	return valid
}

func (session *remoteSession) touch(now time.Time) {
	session.recordHopTraffic(false, now)
	session.recordUserActivity(now)
}

// recordHopTraffic tracks per-hop transport liveness (including WebSocket
// ping/pong and heartbeat frames) without resetting interactive idle expiry.
func (session *remoteSession) recordHopTraffic(browserHop bool, now time.Time) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return
	}
	if browserHop {
		session.lastBrowserTraffic = now
		return
	}
	session.lastAgentTraffic = now
}

// recordUserActivity records real non-heartbeat terminal/file traffic so
// remote_idle_timeout_minutes accurately disconnects unattended sessions.
func (session *remoteSession) recordUserActivity(now time.Time) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return
	}
	session.LastActivity = now
}

func (session *remoteSession) hopHasRecentTraffic(browserHop bool, now time.Time) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	last := session.lastAgentTraffic
	if browserHop {
		last = session.lastBrowserTraffic
	}
	return remoteHasRecentTraffic(last, now)
}

func (session *remoteSession) stale(now time.Time) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.isStaleLocked(now)
}

func (session *remoteSession) isStaleLocked(now time.Time) bool {
	if session.closed {
		return true
	}
	if session.mcp {
		return session.mcpInactive(now)
	}
	if session.StartedAt.IsZero() {
		return !now.Before(session.ExpiresAt)
	}
	lastActivity := session.LastActivity
	if lastActivity.IsZero() {
		lastActivity = session.StartedAt
	}
	return now.Sub(lastActivity) > currentRemoteIdleTimeout() || now.Sub(session.StartedAt) > remoteMaxDuration
}

func currentRemoteIdleTimeout() time.Duration {
	minutes, err := config.GetAs[int](config.RemoteIdleTimeoutMinutesKey, config.DefaultRemoteIdleTimeoutMinutes)
	if err != nil || minutes <= 0 {
		return remoteIdleTimeout
	}
	if minutes < config.RemoteIdleTimeoutMinMinutes {
		minutes = config.RemoteIdleTimeoutMinMinutes
	}
	if minutes > config.RemoteIdleTimeoutMaxMinutes {
		minutes = config.RemoteIdleTimeoutMaxMinutes
	}
	return time.Duration(minutes) * time.Minute
}

func (session *remoteSession) mcpInactive(now time.Time) bool {
	return !session.ExpiresAt.IsZero() && !now.Before(session.ExpiresAt)
}

func mcpSessionLimit(session *remoteSession, now time.Time) time.Time {
	if !session.ExpiresAt.IsZero() {
		return session.ExpiresAt
	}
	return now
}

func (session *remoteSession) pendingAgentTicket() string {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.AgentTicket
}

var (
	sessionsMu sync.RWMutex
	sessions   = make(map[string]*remoteSession)
)

func peekRemoteSessionAdmission(loginSession, uuid string) error {
	if metricstore.EntityWritesBlocked(uuid) {
		return errors.New("client is being deleted")
	}
	loginSession = accounts.SessionLookupKey(loginSession)
	sessionsMu.Lock()
	now := time.Now()
	live := 0
	loginCount := 0
	for _, existing := range sessions {
		if existing == nil || existing.stale(now) {
			continue
		}
		live++
		if existing.LoginSession == loginSession {
			loginCount++
		}
	}
	sessionsMu.Unlock()
	if live >= maxRemoteSessions {
		return errRemoteSessionLimit
	}
	if loginCount >= maxRemoteSessionsPerLogin {
		return errLoginSessionLimit
	}
	return nil
}

func putSession(session *remoteSession) error {
	if session != nil {
		session.LoginSession = accounts.SessionLookupKey(session.LoginSession)
	}
	sessionsMu.Lock()
	now := time.Now()
	pruned := takeStaleSessionsLocked(now)
	blocked := metricstore.EntityWritesBlocked(session.UUID)
	loginCount := 0
	if !blocked {
		for _, existing := range sessions {
			if existing != nil && existing.LoginSession == session.LoginSession {
				loginCount++
			}
		}
	}
	overGlobal := len(sessions) >= maxRemoteSessions
	overLogin := loginCount >= maxRemoteSessionsPerLogin
	if !blocked && !overGlobal && !overLogin {
		sessions[session.ID] = session
	}
	sessionsMu.Unlock()
	closeTakenSessions(pruned)
	if blocked {
		return errors.New("client is being deleted")
	}
	if overGlobal {
		return errRemoteSessionLimit
	}
	if overLogin {
		return errLoginSessionLimit
	}
	return nil
}

func takeStaleSessionsLocked(now time.Time) []*remoteSession {
	pruned := make([]*remoteSession, 0)
	for id, session := range sessions {
		if session == nil || session.stale(now) {
			delete(sessions, id)
			if session != nil {
				pruned = append(pruned, session)
			}
		}
	}
	return pruned
}

func getSession(id string) *remoteSession {
	sessionsMu.RLock()
	defer sessionsMu.RUnlock()
	return sessions[id]
}

func deleteSession(id string) {
	sessionsMu.Lock()
	session := sessions[id]
	delete(sessions, id)
	sessionsMu.Unlock()
	closeTakenSessions([]*remoteSession{session})
}

func closeTakenSessions(taken []*remoteSession) {
	for _, session := range taken {
		if session == nil {
			continue
		}
		agent_runtime.RemoveV2RemoteRequest(session.UUID, session.ID)
		session.mu.Lock()
		if session.closed {
			session.mu.Unlock()
			continue
		}
		session.closed = true
		browser := session.Browser
		agent := session.Agent
		session.mu.Unlock()
		if browser != nil {
			_ = browser.Close()
		}
		if agent != nil {
			_ = agent.Close()
		}
	}
}

func deleteOwnedSession(id, userUUID, loginSession string) bool {
	session := getSession(id)
	if session == nil {
		return true
	}
	session.mu.Lock()
	owned := !session.closed && session.UserUUID == userUUID && session.LoginSession == accounts.SessionLookupKey(loginSession)
	session.mu.Unlock()
	if !owned {
		return false
	}
	deleteSession(id)
	return true
}

func CloseClientSessions(uuid string) {
	closeMatching(func(session *remoteSession) bool {
		return session.UUID == uuid
	})
}

func CloseLoginSessions(loginSession string) {
	if loginSession == "" {
		return
	}
	closeMatching(func(session *remoteSession) bool {
		return session.LoginSession == accounts.SessionLookupKey(loginSession)
	})
}

func CloseUserSessions(userUUID string) {
	if userUUID == "" {
		return
	}
	closeMatching(func(session *remoteSession) bool {
		return session.UserUUID == userUUID
	})
}

func CloseAllRemoteSessions() {
	closeMatching(func(*remoteSession) bool { return true })
}

func CloseMCPLeaseSessions(leaseID string) {
	if leaseID == "" {
		return
	}
	closeMatching(func(session *remoteSession) bool {
		return session.mcp && session.leaseID == leaseID
	})
}

func CountMCPLeaseSessions(leaseID string) int {
	if leaseID == "" {
		return 0
	}
	sessionsMu.RLock()
	defer sessionsMu.RUnlock()
	count := 0
	now := time.Now()
	for _, session := range sessions {
		if session != nil && session.mcp && session.leaseID == leaseID && !session.stale(now) {
			count++
		}
	}
	return count
}

func closeMatching(match func(*remoteSession) bool) {
	sessionsMu.RLock()
	ids := make([]string, 0)
	for id, session := range sessions {
		if session != nil && match(session) {
			ids = append(ids, id)
		}
	}
	sessionsMu.RUnlock()
	for _, id := range ids {
		deleteSession(id)
	}
}

func ticketsEqual(left, right string) bool {
	if left == "" || len(left) != len(right) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}

func loginStillValid(userUUID, loginSession string) bool {
	return accounts.SessionStillValid(userUUID, loginSession)
}
