package agy

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const sessionRetention = 7 * 24 * time.Hour

// Completed sessions and suspended client-tool waits load the native session.
// Interrupted turns retain authoritative history and rebuild before continuing.
// This encrypted index retains
// authoritative wire history so an explicit instruction/history change can be
// rebuilt without re-executing tools. The official session remains in AGY's DB.
type savedSession struct {
	RecoveryFailure                            string                      `json:",omitempty"`
	FailedRecoveryResponses                    []string                    `json:",omitempty"`
	RequestInputItems                          int                         `json:",omitempty"`
	HandoffRecoveries                          []string                    `json:",omitempty"`
	RequestReplayKey                           string                      `json:",omitempty"`
	ClientBindings                             []string                    `json:",omitempty"`
	RecoveryOverlays                           []recoveryOverlay           `json:",omitempty"`
	NativeToolIDs                              []string                    `json:",omitempty"`
	RemoteRetainedBytes                        int                         `json:",omitempty"`
	RemoteBindings                             map[string]remoteMCPBinding `json:",omitempty"`
	DeferredTools                              []tool                      `json:",omitempty"`
	OfficialToolsVersion                       int
	ID, Owner, Model, System, ToolHash, Effort string
	Tools                                      []tool
	AdvertisedTools, LoadedTools               []tool
	History                                    []string
	Items                                      []map[string]any
	Responses                                  map[string]bool
	Last                                       time.Time
	WaitingTools                               []savedWaitingTool `json:",omitempty"`
	WaitAt                                     time.Time          `json:",omitempty"`
	Interrupted                                bool               `json:",omitempty"`
	InterruptedOutput                          []map[string]any   `json:",omitempty"`
}

// A client action already delivered must be restored as a result waiter, never
// as a new execution. Synchronization channels belong only to the live process.
type savedWaitingTool struct {
	RequestKey                             string                  `json:",omitempty"`
	Remote                                 *savedRemoteMCPApproval `json:",omitempty"`
	ProjectionVersion                      int                     `json:",omitempty"`
	Route                                  string                  `json:",omitempty"`
	BatchID                                string                  `json:",omitempty"`
	ObservationRequest, ObservationSession string                  `json:",omitempty"`
	ID                                     string
	Tool                                   tool
	Arguments                              map[string]any
	Ready                                  bool
	Output                                 any
	Update                                 string
	Extra                                  []any
}

type sessionDiskCache struct {
	db    *sql.DB
	crypt cipher.AEAD
	key   []byte
	count atomic.Int64
	mu    sync.Mutex
}

func openSessionDiskCache(home, secret string) (*sessionDiskCache, error) {
	path := filepath.Join(home, "portal-sessions.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	if err = os.Chmod(path, 0600); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	key := sha256.Sum256([]byte("cliproxy-portal/agy/session-cache/v1\x00" + secret))
	block, _ := aes.NewCipher(key[:])
	aead, _ := cipher.NewGCM(block)
	d := &sessionDiskCache{db: db, crypt: aead, key: key[:]}
	for _, statement := range []string{
		"PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON", "PRAGMA busy_timeout=3000", "PRAGMA synchronous=NORMAL", "PRAGMA cache_size=-2048", "PRAGMA mmap_size=0",
		`CREATE TABLE IF NOT EXISTS cache_meta (id INTEGER PRIMARY KEY, value BLOB NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS sessions (id TEXT PRIMARY KEY, owner TEXT NOT NULL, model TEXT NOT NULL, history_key TEXT NOT NULL, last_ms INTEGER NOT NULL, ready INTEGER NOT NULL, payload BLOB NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS sessions_history ON sessions(owner,model,history_key)`,
		`CREATE INDEX IF NOT EXISTS sessions_expiry ON sessions(last_ms)`,
		`CREATE TABLE IF NOT EXISTS responses (owner TEXT NOT NULL, response TEXT NOT NULL, session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE, PRIMARY KEY(owner,response))`,
		`CREATE INDEX IF NOT EXISTS responses_session ON responses(session_id)`,
		`CREATE TABLE IF NOT EXISTS session_tail_routes (session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,owner TEXT NOT NULL,model TEXT NOT NULL,history_key TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS session_tail_lookup ON session_tail_routes(owner,model,history_key)`,
		`CREATE TABLE IF NOT EXISTS session_client_routes (owner TEXT NOT NULL,model TEXT NOT NULL,client_key TEXT NOT NULL,session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,PRIMARY KEY(owner,model,client_key,session_id))`,
		`CREATE INDEX IF NOT EXISTS session_client_session ON session_client_routes(session_id)`,
		`CREATE TABLE IF NOT EXISTS session_handoff_routes (owner TEXT NOT NULL,request_key TEXT NOT NULL,session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,PRIMARY KEY(owner,request_key,session_id))`,
		`CREATE INDEX IF NOT EXISTS session_handoff_session ON session_handoff_routes(session_id)`,
		`CREATE TABLE IF NOT EXISTS session_late_result_routes (owner TEXT NOT NULL,model TEXT NOT NULL,call_key TEXT NOT NULL,session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,PRIMARY KEY(owner,model,call_key,session_id))`,
		`CREATE INDEX IF NOT EXISTS session_late_result_session ON session_late_result_routes(session_id)`,
		`CREATE TABLE IF NOT EXISTS tool_record_archives (id TEXT PRIMARY KEY,owner TEXT NOT NULL,expires_ms INTEGER NOT NULL,payload BLOB NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS tool_record_expiry ON tool_record_archives(expires_ms)`,
		`CREATE TABLE IF NOT EXISTS remote_mcp_attempts (id TEXT PRIMARY KEY,owner TEXT NOT NULL,expires_ms INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS remote_mcp_attempt_expiry ON remote_mcp_attempts(expires_ms)`,
		`CREATE TABLE IF NOT EXISTS response_replays (key TEXT PRIMARY KEY, expires_ms INTEGER NOT NULL, payload BLOB NOT NULL)`,
	} {
		if _, err = db.Exec(statement); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	var marker []byte
	err = db.QueryRow(`SELECT value FROM cache_meta WHERE id=1`).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		marker, err = d.seal("cache-key", []byte("portal-session-cache-v1"))
		if err == nil {
			_, err = db.Exec(`INSERT INTO cache_meta(id,value) VALUES(1,?)`, marker)
		}
	} else if err == nil {
		var plain []byte
		plain, err = d.open("cache-key", marker)
		if err == nil && string(plain) != "portal-session-cache-v1" {
			err = errors.New("invalid AGY session cache key")
		}
	}
	if err == nil {
		// Retire the old duplicate-request ledger, including interrupted requests
		// left by earlier versions. Session history and tool results remain intact.
		_, err = db.Exec(`DROP TABLE IF EXISTS prompt_attempts`)
	}
	if err == nil {
		err = d.upgradeHistoryIndex()
	}
	if err == nil {
		_, err = db.Exec(`DELETE FROM response_replays WHERE expires_ms<?`, time.Now().UnixMilli())
	}
	if err == nil {
		var count int64
		err = db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&count)
		d.count.Store(count)
	}
	if err != nil {
		_ = db.Close()
		return nil, errors.New("AGY session cache cannot be opened or decrypted")
	}
	return d, nil
}

func (d *sessionDiskCache) seal(id string, plain []byte) ([]byte, error) {
	nonce := make([]byte, d.crypt.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return d.crypt.Seal(nonce, nonce, plain, []byte(id)), nil
}
func (d *sessionDiskCache) open(id string, sealed []byte) ([]byte, error) {
	n := d.crypt.NonceSize()
	if len(sealed) < n+d.crypt.Overhead() {
		return nil, errors.New("invalid AGY session cache")
	}
	return d.crypt.Open(nil, sealed[:n], sealed[n:], []byte(id))
}
func (d *sessionDiskCache) hash(v string) string {
	h := hmac.New(sha256.New, d.key)
	_, _ = h.Write([]byte(v))
	return hex.EncodeToString(h.Sum(nil))
}
func (d *sessionDiskCache) historyKeys(history []string) []string {
	h := hmac.New(sha256.New, d.key)
	keys := make([]string, 0, len(history))
	for _, fp := range history {
		_, _ = h.Write([]byte(fp + "\n"))
		keys = append(keys, hex.EncodeToString(h.Sum(nil)))
	}
	return keys
}

func (d *sessionDiskCache) routingKey(v savedSession) string {
	history := v.History
	if len(v.Items) > 0 {
		items, ok := recoveryProjection(v.Items, v.RecoveryOverlays)
		if !ok {
			return ""
		}
		history = routingFingerprints(items)
	}
	keys := d.historyKeys(history)
	if len(keys) == 0 {
		return ""
	}
	return keys[len(keys)-1]
}

// Reindex existing encrypted records once, before serving requests. Only a page
// of IDs and one decrypted payload are retained; normal requests stay indexed.
func (d *sessionDiskCache) upgradeHistoryIndex() error {
	const version = "function-argument-history-routes-v8"
	var marker []byte
	err := d.db.QueryRow(`SELECT value FROM cache_meta WHERE id=2`).Scan(&marker)
	if err == nil && string(marker) == version {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	lastID := ""
	for {
		rows, err := d.db.Query(`SELECT id FROM sessions WHERE id>? ORDER BY id LIMIT 64`, lastID)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			ids = append(ids, id)
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		tx, err := d.db.Begin()
		if err != nil {
			return err
		}
		for _, id := range ids {
			var payload []byte
			if err = tx.QueryRow(`SELECT payload FROM sessions WHERE id=?`, id).Scan(&payload); err != nil {
				break
			}
			var plain []byte
			plain, err = d.open(id, payload)
			if err != nil {
				break
			}
			var v savedSession
			if err = unmarshalExact(plain, &v); err != nil {
				break
			}
			if v.ID != id {
				err = errors.New("invalid AGY session routing state")
				break
			}
			if err = d.putLateResultRoutes(tx, v); err != nil {
				break
			}
			if _, err = tx.Exec(`UPDATE sessions SET history_key=? WHERE id=?`, d.routingKey(v), id); err != nil {
				break
			}
			if _, err = tx.Exec(`DELETE FROM session_tail_routes WHERE session_id=?`, id); err != nil {
				break
			}
			if key := savedDetachedKey(d, v); key != "" {
				_, err = tx.Exec(`INSERT INTO session_tail_routes(session_id,owner,model,history_key) VALUES(?,?,?,?)`, id, d.hash(v.Owner), d.hash(v.Model), key)
				if err != nil {
					break
				}
			}
		}
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		lastID = ids[len(ids)-1]
	}
	_, err = d.db.Exec(`INSERT INTO cache_meta(id,value) VALUES(2,?) ON CONFLICT(id) DO UPDATE SET value=excluded.value`, []byte(version))
	return err
}
func snapshotSession(s *session) savedSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return snapshotSessionLocked(s)
}

func snapshotSessionLocked(s *session) savedSession {
	responses := map[string]bool{}
	for id, usable := range s.responses {
		responses[id] = usable
	}
	return savedSession{RecoveryFailure: s.recoveryFailure, FailedRecoveryResponses: append([]string(nil), s.failedRecoveryResponses...), RequestInputItems: s.requestInputItems, HandoffRecoveries: append([]string(nil), s.handoffRecoveries...), RequestReplayKey: s.requestReplayKey, ClientBindings: append([]string(nil), s.clientBindings...), RecoveryOverlays: cloneRecoveryOverlays(s.recoveryOverlays), NativeToolIDs: append([]string(nil), s.nativeToolOrder...), RemoteRetainedBytes: s.remoteRetainedBytes, RemoteBindings: savedRemoteBindings(s.tools), DeferredTools: s.deferredTools, OfficialToolsVersion: s.officialVersion, ID: s.ID, Owner: s.owner, Model: s.model, System: s.system, ToolHash: s.toolHash, Effort: s.effort, Tools: s.tools, AdvertisedTools: s.advertisedTools, LoadedTools: s.loadedTools, History: append([]string(nil), s.history...), Items: append([]map[string]any(nil), s.items...), Responses: responses, Last: s.last, Interrupted: s.interrupted, InterruptedOutput: copyItems(s.interruptedOutput)}
}
func (d *sessionDiskCache) put(v savedSession, ready bool) error {
	if !safeNativeSessionID(v.ID) || v.Owner == "" {
		return errors.New("invalid AGY session state")
	}
	plain, err := json.Marshal(v)
	if err != nil || len(plain) > MaxBody*2 {
		return errors.New("AGY session routing state is too large")
	}
	payload, err := d.seal(v.ID, plain)
	if err != nil {
		return err
	}
	lastKey := d.routingKey(v)
	d.mu.Lock()
	defer d.mu.Unlock()
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Validate corrections before any snapshot/index replacement.
	if _, ok := recoveredClientCalls(v.Items, v.RecoveryOverlays); !ok {
		return errors.New("invalid AGY recovered client result state")
	}
	r, err := tx.Exec(`INSERT OR IGNORE INTO sessions(id,owner,model,history_key,last_ms,ready,payload) VALUES(?,?,?,?,?,?,?)`, v.ID, d.hash(v.Owner), d.hash(v.Model), lastKey, v.Last.UnixMilli(), ready, payload)
	if err != nil {
		return err
	}
	inserted, _ := r.RowsAffected()
	if inserted == 0 {
		_, err = tx.Exec(`UPDATE sessions SET owner=?,model=?,history_key=?,last_ms=?,ready=?,payload=? WHERE id=?`, d.hash(v.Owner), d.hash(v.Model), lastKey, v.Last.UnixMilli(), ready, payload, v.ID)
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`DELETE FROM responses WHERE session_id=?`, v.ID); err != nil {
		return err
	}
	if ready {
		for id, usable := range v.Responses {
			if usable {
				if _, err = tx.Exec(`INSERT INTO responses(owner,response,session_id) VALUES(?,?,?)`, d.hash(v.Owner), d.hash(id), v.ID); err != nil {
					return err
				}
			}
		}
	}
	if _, err = tx.Exec(`DELETE FROM session_tail_routes WHERE session_id=?`, v.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM session_client_routes WHERE session_id=?`, v.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM session_handoff_routes WHERE session_id=?`, v.ID); err != nil {
		return err
	}
	requestKeys := map[string]bool{}
	for _, w := range v.WaitingTools {
		if w.RequestKey == "" || requestKeys[w.RequestKey] {
			continue
		}
		if len(w.RequestKey) != 64 {
			return errors.New("invalid AGY handoff request identity")
		}
		requestKeys[w.RequestKey] = true
		if _, err = tx.Exec(`INSERT INTO session_handoff_routes(owner,request_key,session_id) VALUES(?,?,?)`, d.hash(v.Owner), w.RequestKey, v.ID); err != nil {
			return err
		}
	}
	if len(v.ClientBindings) > clientBindingLimit {
		return errors.New("too many AGY client bindings")
	}
	for _, key := range v.ClientBindings {
		if len(key) != 64 {
			return errors.New("invalid AGY client binding")
		}
		if _, err = tx.Exec(`INSERT INTO session_client_routes(owner,model,client_key,session_id) VALUES(?,?,?,?)`, d.hash(v.Owner), d.hash(v.Model), key, v.ID); err != nil {
			return err
		}
	}
	if ready {
		if key := savedDetachedKey(d, v); key != "" {
			if _, err = tx.Exec(`INSERT INTO session_tail_routes(session_id,owner,model,history_key) VALUES(?,?,?,?)`, v.ID, d.hash(v.Owner), d.hash(v.Model), key); err != nil {
				return err
			}
		}
	}
	if err = d.putLateResultRoutes(tx, v); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		d.count.Add(inserted)
	}
	return err
}

// Candidate lookup is indexed and paged. Canonical keys tolerate renamed tool
// IDs, while the shared memory/disk matcher checks actual content and call links.
func (d *sessionDiskCache) find(owner string, r request, live map[string]bool) (*session, error) {
	r.Items = canonicalHistoryItems(r.Items)
	if s, err := d.findLateResultSession(owner, r, live); err != nil || s != nil {
		return s, err
	}
	cutoff := time.Now().Add(-sessionRetention).UnixMilli()
	load := func(id string) (*session, error) {
		if live[id] {
			return nil, nil
		}
		s, err := d.loadSession(id, owner, cutoff)
		if err != nil || s == nil {
			return nil, err
		}
		if !sessionMatchesRequest(s, r) {
			return nil, nil
		}
		return s, nil
	}
	if r.Previous != "" {
		var id string
		err := d.db.QueryRow(`SELECT s.id FROM responses r JOIN sessions s ON s.id=r.session_id WHERE r.owner=? AND r.response=? AND s.ready=1 AND s.last_ms>=?`, d.hash(owner), d.hash(r.Previous), cutoff).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return load(id)
	}
	keys := d.historyKeys(routingFingerprints(r.Items))
	// Legacy metadata without wire items can only support strict fingerprints,
	// exactly as an in-memory session without those items does.
	seenKeys := make(map[string]bool, len(keys))
	for _, key := range keys {
		seenKeys[key] = true
	}
	for _, key := range d.historyKeys(requestFingerprints(r.Items)) {
		if !seenKeys[key] {
			keys = append(keys, key)
			seenKeys[key] = true
		}
	}
	var found *session
	for len(keys) > 0 {
		n := min(256, len(keys))
		cursor := ""
		for {
			args := []any{d.hash(owner), d.hash(r.Model)}
			for _, key := range keys[:n] {
				args = append(args, key)
			}
			args = append(args, d.hash(owner), d.hash(r.Model))
			for _, key := range keys[:n] {
				args = append(args, key)
			}
			args = append(args, cutoff, cursor)
			marks := strings.TrimSuffix(strings.Repeat("?,", n), ",")
			q := `SELECT id FROM sessions WHERE id IN (SELECT id FROM sessions INDEXED BY sessions_history WHERE owner=? AND model=? AND history_key IN (` + marks + `) UNION SELECT session_id FROM session_tail_routes WHERE owner=? AND model=? AND history_key IN (` + marks + `)) AND ready=1 AND last_ms>=? AND id>? ORDER BY id LIMIT 128`
			rows, err := d.db.Query(q, args...)
			if err != nil {
				return nil, err
			}
			var ids []string
			for rows.Next() {
				var id string
				if err = rows.Scan(&id); err != nil {
					break
				}
				ids = append(ids, id)
			}
			if err == nil {
				err = rows.Err()
			}
			_ = rows.Close()
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				s, err := load(id)
				if err != nil {
					return nil, err
				}
				if s == nil {
					continue
				}
				if found != nil && found.ID != s.ID {
					return nil, fail(409, "ambiguous_session", "无法确认 AGY 会话，请新建对话")
				}
				found = s
			}
			if len(ids) < 128 {
				break
			}
			cursor = ids[len(ids)-1]
		}
		keys = keys[n:]
	}
	return found, nil
}

func (d *sessionDiskCache) loadSession(id, owner string, cutoff int64) (*session, error) {
	var payload []byte
	if err := d.db.QueryRow(`SELECT payload FROM sessions WHERE id=? AND ready=1 AND last_ms>=?`, id, cutoff).Scan(&payload); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	plain, err := d.open(id, payload)
	if err != nil {
		return nil, err
	}
	var v savedSession
	if unmarshalExact(plain, &v) != nil || v.ID != id || v.Owner != owner {
		return nil, errors.New("invalid AGY session routing state")
	}
	if len(v.Items) > 0 {
		v.Items = canonicalHistoryItems(v.Items)
		v.History = requestFingerprints(v.Items)
	}
	s := &session{deferredTools: filterClientTools(v.DeferredTools), ID: v.ID, owner: v.Owner, model: v.Model, system: v.System, toolHash: v.ToolHash, effort: v.Effort, tools: v.Tools, history: v.History, items: v.Items, responses: v.Responses, last: v.Last, persisted: true}
	s.recoveryOverlays = cloneRecoveryOverlays(v.RecoveryOverlays)
	s.clientBindings = append([]string(nil), v.ClientBindings...)
	s.requestReplayKey = v.RequestReplayKey
	s.requestInputItems = v.RequestInputItems
	s.handoffRecoveries = append([]string(nil), v.HandoffRecoveries...)
	s.failedRecoveryResponses = append([]string(nil), v.FailedRecoveryResponses...)
	s.recoveryFailure = v.RecoveryFailure
	if _, ok := recoveryProjection(s.items, s.recoveryOverlays); !ok {
		return nil, errors.New("invalid AGY recovery overlay")
	}
	if _, ok := recoveredClientCalls(s.items, s.recoveryOverlays); !ok {
		return nil, errors.New("invalid AGY late client result record")
	}
	if len(v.NativeToolIDs) > nativeToolIdentityLimit {
		v.NativeToolIDs = v.NativeToolIDs[len(v.NativeToolIDs)-nativeToolIdentityLimit:]
	}
	s.nativeToolEpochs = map[string]uint64{}
	for _, key := range v.NativeToolIDs {
		if len(key) != 64 {
			continue
		}
		if _, exists := s.nativeToolEpochs[key]; exists {
			continue
		}
		s.nativeToolEpochs[key] = 0
		s.nativeToolOrder = append(s.nativeToolOrder, key)
	}
	s.remoteRetainedBytes = v.RemoteRetainedBytes
	retained := 0
	for _, item := range v.Items {
		if item["type"] == "mcp_call" {
			data, _ := json.Marshal(item)
			retained += len(data)
		}
	}
	if retained > s.remoteRetainedBytes {
		s.remoteRetainedBytes = retained
	}
	s.interrupted, s.interruptedOutput = v.Interrupted, v.InterruptedOutput
	if len(v.WaitingTools) > 0 {
		s.waitAt = v.WaitAt
		s.pending = map[string]*pendingTool{}
		wireResults := map[string]map[string]any{}
		for _, item := range v.Items {
			if isToolResultItem(stringField(item, "type")) {
				wireResults[resultCallID(item)] = item
			}
		}
		for _, saved := range v.WaitingTools {
			if saved.ID == "" || s.pending[saved.ID] != nil {
				return nil, errors.New("invalid AGY waiting tool state")
			}
			c := &pendingTool{ProjectionVersion: saved.ProjectionVersion, Route: saved.Route, BatchID: saved.BatchID, ResultItem: wireResults[saved.ID], traceRequest: saved.ObservationRequest, traceSession: saved.ObservationSession, ID: saved.ID, Tool: saved.Tool, Arguments: saved.Arguments, Delivered: true, Relayed: true, Ready: make(chan struct{}), Update: saved.Update, Extra: saved.Extra}
			c.requestKey = saved.RequestKey
			if saved.Ready {
				c.Output, c.OutputHash = saved.Output, digest(saved.Output)
				close(c.Ready)
			}
			s.pending[c.ID] = c
			restoreRemoteWaiting(c, saved)
		}
	}
	canonicalSessionHistory(s)
	if len(s.items) > 0 {
		s.history = requestFingerprints(s.items)
	}
	s.advertisedTools, s.loadedTools = v.AdvertisedTools, v.LoadedTools
	s.officialVersion = v.OfficialToolsVersion
	s.tools = filterClientTools(s.tools)
	s.advertisedTools = filterClientTools(s.advertisedTools)
	s.loadedTools = filterClientTools(s.loadedTools)
	if s.advertisedTools == nil {
		s.advertisedTools = append([]tool{}, v.Tools...)
	}
	restoreRemoteBindings(s.tools, v.RemoteBindings)
	restoreRemoteBindings(s.advertisedTools, v.RemoteBindings)
	restoreRemoteBindings(s.loadedTools, v.RemoteBindings)
	return s, nil
}

func (m *Manager) saveSession(s *session, ready bool) error {
	if m.disk == nil || s.internal {
		return nil
	}
	err := m.disk.put(snapshotSession(s), ready)
	m.mu.Lock()
	m.cacheError = err != nil
	m.mu.Unlock()
	if err != nil {
		return fail(503, "session_cache_unavailable", "AGY 会话缓存暂不可用，当前上下文未移入硬盘")
	}
	s.mu.Lock()
	s.persisted = ready
	s.mu.Unlock()
	return nil
}

func (m *Manager) archiveSession(ctx context.Context, s *session) error {
	s.mu.Lock()
	idle := !s.running && s.waitAt.IsZero() && !s.loading
	hasHistory := len(s.history) > 0
	s.mu.Unlock()
	if !idle {
		return fail(409, "session_busy", "AGY 会话仍在运行，不能转存硬盘")
	}
	if m.disk != nil && !s.internal && hasHistory && s.proc.canLoad {
		if err := m.saveSession(s, true); err != nil {
			return err
		}
	}
	if s.ID != "" && s.proc != nil && s.proc.alive() {
		if err := s.proc.call(ctx, "session/close", map[string]string{"sessionId": s.ID}, nil); err != nil {
			return err
		}
	}
	s.cancel()
	return nil
}

func (m *Manager) restoreSession(ctx context.Context, s *session, r request) (*session, error) {
	system, err := systemText(r)
	if err != nil {
		return nil, err
	}
	if s.model != r.Model || s.system != digest(system) {
		return nil, fail(409, "session_changed", "AGY 会话的模型或系统指令发生变化，请新建对话")
	}
	return m.restoreNativeSession(ctx, s, r)
}

// The checkpoint path verifies owner, model and exact history separately. It
// loads the same native ID without substituting the summary's system prompt.
func (m *Manager) restoreNativeSession(ctx context.Context, s *session, r request) (*session, error) {
	release, err := m.claimSessionRecovery(s)
	if err != nil {
		return nil, err
	}
	defer release()
	p, err := m.ensure(ctx)
	if err != nil {
		return nil, err
	}
	if !p.canLoad {
		return nil, fail(503, "session_restore_unsupported", "当前 AGY 版本不支持恢复硬盘会话")
	}
	if p.capabilitySupported("native_load_requires_record_check") {
		cursor, checkErr := nativeUsageCursor(ctx, m.cfg.Home, s.ID)
		if os.IsNotExist(checkErr) || checkErr == nil && cursor < 0 {
			return nil, fail(409, "native_session_missing", "原 AGY 原生记录已不存在或没有历史，未将空会话当作恢复成功")
		}
		if checkErr != nil {
			return nil, fail(503, "session_restore_failed", "无法确认原 AGY 记录，原缓存已保留")
		}
	}
	s.life, s.cancel = context.WithCancel(m.life)
	s.tenant, s.secret = newID("s_"), newID("token_")
	if s.pending == nil {
		s.pending = map[string]*pendingTool{}
	}
	s.reported = map[string]reportedTool{}
	s.events = make(chan agentEvent, 256)
	s.proc = p
	s.catalogRefreshExperiment = m.cfg.ExperimentalCatalogRefresh
	s.loading = true
	victim, ok := m.reserveSession(s)
	if !ok {
		s.cancel()
		return nil, fail(429, "session_limit", "AGY 会话已满，请先完成当前交互")
	}
	if victim != nil {
		err = m.archiveSession(ctx, victim)
		victim.requestMu.Unlock()
		if err != nil {
			m.drop(s)
			m.mu.Lock()
			m.sessions[victim.tenant] = victim
			m.mu.Unlock()
			return nil, err
		}
	}
	params := map[string]any{"sessionId": s.ID, "cwd": filepath.Join(m.cfg.Home, "workspace"), "mcpServers": []any{map[string]any{"type": "http", "name": bridgeName, "url": m.mcpURL + s.tenant, "headers": []any{map[string]string{"name": "Authorization", "value": "Bearer " + s.secret}}}}}
	c, done := shortContext(ctx)
	defer done()
	var n newSession
	if err = p.call(c, "session/load", params, &n); err != nil {
		m.drop(s)
		if isMissingSession(err) {
			return nil, err
		}
		return nil, fail(503, "session_restore_failed", "AGY 硬盘会话恢复失败，原缓存已保留")
	}
	if n.ID != "" && n.ID != s.ID {
		m.drop(s)
		return nil, fail(503, "session_restore_failed", "AGY 返回了不同的会话身份，原缓存已保留")
	}
	s.mu.Lock()
	s.options = n.Options
	s.mu.Unlock()
	p.observeCapability("session_load")
	if err = m.selectOptions(c, s, r); err != nil {
		m.drop(s)
		return nil, err
	}
	// A loaded native session can advance beyond the archived wire history.
	// Invalidate that old recovery point once on load; do not rewrite the full
	// session after every generation. The next removal saves current state.
	if m.disk != nil {
		if _, err = m.disk.db.Exec(`UPDATE sessions SET ready=0 WHERE id=?`, s.ID); err != nil {
			m.drop(s)
			return nil, fail(503, "session_cache_unavailable", "AGY 恢复索引暂时无法更新")
		}
	}
	if !r.bindRequest {
		s.mu.Lock()
		s.loading = false
		s.mu.Unlock()
	}
	return s, nil
}

func (m *Manager) pruneSessionCache(now time.Time) error {
	if m.disk == nil {
		return nil
	}
	// Serialize pruning with generations and catalog loads; no in-flight turn or
	// tool result may be removed even if the wall clock jumps forward.
	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	default:
		return nil
	}
	if _, err := m.disk.db.Exec(`DELETE FROM tool_record_archives WHERE expires_ms<=?`, now.UnixMilli()); err != nil {
		return err
	}
	if _, err := m.disk.db.Exec(`DELETE FROM remote_mcp_attempts WHERE expires_ms<=?`, now.UnixMilli()); err != nil {
		return err
	}
	m.mu.Lock()
	live := map[string]bool{}
	for _, s := range m.sessions {
		live[s.ID] = true
	}
	m.mu.Unlock()
	rows, err := m.disk.db.Query(`SELECT id FROM sessions WHERE last_ms<? LIMIT 128`, now.Add(-sessionRetention).UnixMilli())
	if err != nil {
		return err
	}
	var expired []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		if !live[id] {
			expired = append(expired, id)
		}
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, id := range expired {
		if !safeNativeSessionID(id) {
			continue
		}
		base := filepath.Join(m.cfg.Home, "agy", "conversations")
		homeReal, e := filepath.EvalSymlinks(m.cfg.Home)
		if e != nil {
			return e
		}
		baseReal, e := filepath.EvalSymlinks(base)
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		if e == nil && baseReal != filepath.Join(homeReal, "agy", "conversations") {
			return errors.New("AGY native cache directory redirects outside its home")
		}
		for _, suffix := range []string{".db-wal", ".db-shm", ".db"} {
			path := filepath.Join(base, id+suffix)
			info, e := os.Lstat(path)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil {
				return e
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return errors.New("invalid AGY native cache file")
			}
			if e = os.Remove(path); e != nil {
				return e
			}
		}
		// Generated images and official transcripts have the same seven-day
		// owner/session retention as their routing index and native database.
		if e = removeOfficialArtifacts(m.cfg.Home, id); e != nil {
			return e
		}
		r, e := m.disk.db.Exec(`DELETE FROM sessions WHERE id=? AND last_ms<?`, id, now.Add(-sessionRetention).UnixMilli())
		if e != nil {
			return e
		}
		n, _ := r.RowsAffected()
		m.disk.count.Add(-n)
	}
	return nil
}
func safeNativeSessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
