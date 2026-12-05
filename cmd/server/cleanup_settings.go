package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limpeza automática de números (ver chatwoot_orphan.go): configuração editável
// no painel (Configurações → "Limpieza de números"), sessões protegidas e registro
// de apagamentos que sobrevive ao restart.
//
// A configuração fica na tabela callfull_settings (key/value JSONB) do banco
// principal; sem linha vale o padrão. É lida ao subir e aplicada sem reiniciar
// quando salva (o ticker da varredura é reprogramado).

const (
	cleanupKeyEnabled = "orphan_cleanup_enabled"
	cleanupKeyGrace   = "orphan_grace_hours"
	cleanupKeySweep   = "orphan_sweep_hours"
	cleanupKeyLogout  = "orphan_logout"

	cleanupGraceMin = 24
	cleanupGraceMax = 720
	cleanupSweepMin = 1
	cleanupSweepMax = 48

	deletionsDefaultLimit = 50
	deletionsMaxLimit     = 500
)

// cleanupSettings: valores efetivos da limpeza.
type cleanupSettings struct {
	// Enabled: false = a limpeza não desvincula nem apaga nada.
	Enabled bool `json:"orphan_cleanup_enabled"`
	// GraceHours: horas entre desvincular (marcar órfã) e apagar a sessão.
	GraceHours int `json:"orphan_grace_hours"`
	// SweepHours: de quanto em quanto tempo se conferem as inboxes.
	SweepHours int `json:"orphan_sweep_hours"`
	// Logout: ao detectar a inbox excluída, desvincula o número na hora. Se false,
	// só marca e apaga ao vencer o prazo.
	Logout bool `json:"orphan_logout"`
}

var defaultCleanup = cleanupSettings{Enabled: true, GraceHours: 168, SweepHours: 12, Logout: true}

func (c cleanupSettings) grace() time.Duration { return time.Duration(c.GraceHours) * time.Hour }
func (c cleanupSettings) sweep() time.Duration { return time.Duration(c.SweepHours) * time.Hour }

func (c cleanupSettings) validate() error {
	if c.GraceHours < cleanupGraceMin || c.GraceHours > cleanupGraceMax {
		return fmt.Errorf("orphan_grace_hours debe estar entre %d y %d horas", cleanupGraceMin, cleanupGraceMax)
	}
	if c.SweepHours < cleanupSweepMin || c.SweepHours > cleanupSweepMax {
		return fmt.Errorf("orphan_sweep_hours debe estar entre %d y %d horas", cleanupSweepMin, cleanupSweepMax)
	}
	return nil
}

// cleanupHolder guarda a configuração em memória (valor zero = padrão) e avisa o
// laço da varredura quando muda.
type cleanupHolder struct {
	mu      sync.RWMutex
	cfg     cleanupSettings
	loaded  bool
	changed chan struct{}
}

func (h *cleanupHolder) get() cleanupSettings {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if !h.loaded {
		return defaultCleanup
	}
	return h.cfg
}

func (h *cleanupHolder) set(c cleanupSettings) {
	h.mu.Lock()
	h.cfg = c
	h.loaded = true
	h.mu.Unlock()
	select {
	case h.notify() <- struct{}{}:
	default:
	}
}

// notify devolve o canal (capacidade 1) que sinaliza "a configuração mudou".
func (h *cleanupHolder) notify() chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.changed == nil {
		h.changed = make(chan struct{}, 1)
	}
	return h.changed
}

// ---------- registro de apagamentos ----------

// deleteOrigin diz de onde veio um apagamento de sessão.
type deleteOrigin struct {
	Kind   string
	Detail string
}

const (
	originAPI           = "api"
	originOrphanCleanup = "orphan_cleanup"
	// caminhos do Restore (ao subir): sessão sem número vinculado, JID ilegível ou
	// sem dispositivo salvo.
	originRestoreUnpaired = "restore_unpaired"
	originRestoreBadJID   = "restore_bad_jid"
	originRestoreNoDevice = "restore_no_device"
)

type deletionRecord struct {
	ID        int64  `json:"id"`
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	JID       string `json:"jid"`
	Phone     string `json:"phone"`
	Origin    string `json:"origin"`
	Detail    string `json:"detail"`
	DeletedAt int64  `json:"deletedAt"` // ms
}

// cleanupPersist: o que a limpeza usa do banco principal (trocável nos testes).
type cleanupPersist interface {
	loadCleanupSettings(ctx context.Context) (cleanupSettings, error)
	saveCleanupSettings(ctx context.Context, c cleanupSettings) error
	insertDeletion(ctx context.Context, r deletionRecord) error
	listDeletions(ctx context.Context, limit int) ([]deletionRecord, error)
	setProtected(ctx context.Context, sid string, v bool) error
}

// persistence devolve o armazenamento da limpeza (nil se não há banco).
func (m *SessionManager) persistence() cleanupPersist {
	if m.persist != nil {
		return m.persist
	}
	if m.store != nil && m.store.db != nil {
		return m.store
	}
	return nil
}

func (m *SessionManager) cleanupCfg() cleanupSettings { return m.cleanup.get() }

// recordDeletion grava o apagamento ANTES de ele acontecer. Falha de gravação não
// impede o apagamento (só fica no log).
func (m *SessionManager) recordDeletion(ctx context.Context, r deletionRecord) {
	p := m.persistence()
	if p == nil {
		return
	}
	if err := p.insertDeletion(ctx, r); err != nil {
		m.log.Error("registrar apagamento de sessão falhou", "session", r.SessionID, "origin", r.Origin, "err", err)
	}
}

// loadCleanup lê a configuração do banco (ao subir) e a registra no log.
func (m *SessionManager) loadCleanup(ctx context.Context) {
	if p := m.persistence(); p != nil {
		c, err := p.loadCleanupSettings(ctx)
		if err != nil {
			m.log.Error("limpeza de números: ler configuração falhou; usando padrão", "err", err)
		} else {
			m.cleanup.set(c)
		}
	}
	c := m.cleanupCfg()
	m.log.Info("limpeza de números: configuração efetiva",
		cleanupKeyEnabled, c.Enabled, cleanupKeyGrace, c.GraceHours, cleanupKeySweep, c.SweepHours, cleanupKeyLogout, c.Logout)
}

// ---------- banco ----------

func (st *sessionStore) loadCleanupSettings(ctx context.Context) (cleanupSettings, error) {
	c := defaultCleanup
	rows, err := st.db.QueryContext(ctx, `SELECT key, value FROM callfull_settings WHERE key = ANY($1)`,
		[]string{cleanupKeyEnabled, cleanupKeyGrace, cleanupKeySweep, cleanupKeyLogout})
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var raw []byte
		if err := rows.Scan(&k, &raw); err != nil {
			return c, err
		}
		switch k {
		case cleanupKeyEnabled:
			_ = json.Unmarshal(raw, &c.Enabled)
		case cleanupKeyLogout:
			_ = json.Unmarshal(raw, &c.Logout)
		case cleanupKeyGrace:
			var n int
			if json.Unmarshal(raw, &n) == nil && n >= cleanupGraceMin && n <= cleanupGraceMax {
				c.GraceHours = n
			}
		case cleanupKeySweep:
			var n int
			if json.Unmarshal(raw, &n) == nil && n >= cleanupSweepMin && n <= cleanupSweepMax {
				c.SweepHours = n
			}
		}
	}
	return c, rows.Err()
}

func (st *sessionStore) saveCleanupSettings(ctx context.Context, c cleanupSettings) error {
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	vals := map[string]any{
		cleanupKeyEnabled: c.Enabled, cleanupKeyGrace: c.GraceHours,
		cleanupKeySweep: c.SweepHours, cleanupKeyLogout: c.Logout,
	}
	for k, v := range vals {
		b, _ := json.Marshal(v)
		if _, err := tx.ExecContext(ctx, `INSERT INTO callfull_settings (key, value, updated_at) VALUES ($1, $2::jsonb, now())
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, k, string(b)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (st *sessionStore) insertDeletion(ctx context.Context, r deletionRecord) error {
	_, err := st.db.ExecContext(ctx, `INSERT INTO session_deletions (session_id, name, jid, origin, detail)
		VALUES ($1, $2, $3, $4, $5)`, r.SessionID, r.Name, r.JID, r.Origin, r.Detail)
	return err
}

func (st *sessionStore) listDeletions(ctx context.Context, limit int) ([]deletionRecord, error) {
	rows, err := st.db.QueryContext(ctx, `SELECT id, session_id, COALESCE(name, ''), COALESCE(jid, ''), origin, COALESCE(detail, ''), deleted_at
		FROM session_deletions ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []deletionRecord{}
	for rows.Next() {
		var r deletionRecord
		var at time.Time
		if err := rows.Scan(&r.ID, &r.SessionID, &r.Name, &r.JID, &r.Origin, &r.Detail, &at); err != nil {
			return nil, err
		}
		r.DeletedAt = at.UnixMilli()
		r.Phone = phoneFromJIDString(r.JID)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (st *sessionStore) setProtected(ctx context.Context, sid string, v bool) error {
	res, err := st.db.ExecContext(ctx, `UPDATE sessions SET protected = $1 WHERE id = $2`, v, sid)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ---------- API ----------

// GET /api/settings/cleanup
func (s *server) handleGetCleanup(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.sessions.cleanupCfg())
}

// PUT /api/settings/cleanup — aceita qualquer subconjunto dos quatro campos.
func (s *server) handlePutCleanup(w http.ResponseWriter, r *http.Request) {
	m := s.sessions
	p := m.persistence()
	if p == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "banco indisponível"})
		return
	}
	var body struct {
		Enabled    *bool `json:"orphan_cleanup_enabled"`
		GraceHours *int  `json:"orphan_grace_hours"`
		SweepHours *int  `json:"orphan_sweep_hours"`
		Logout     *bool `json:"orphan_logout"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON inválido"})
		return
	}
	c := m.cleanupCfg()
	if body.Enabled != nil {
		c.Enabled = *body.Enabled
	}
	if body.GraceHours != nil {
		c.GraceHours = *body.GraceHours
	}
	if body.SweepHours != nil {
		c.SweepHours = *body.SweepHours
	}
	if body.Logout != nil {
		c.Logout = *body.Logout
	}
	if err := c.validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := p.saveCleanupSettings(r.Context(), c); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	m.cleanup.set(c)
	m.log.Info("limpeza de números: configuração alterada",
		cleanupKeyEnabled, c.Enabled, cleanupKeyGrace, c.GraceHours, cleanupKeySweep, c.SweepHours, cleanupKeyLogout, c.Logout)
	writeJSON(w, http.StatusOK, c)
}

// GET /api/settings/deletions?limit=50
func (s *server) handleListDeletions(w http.ResponseWriter, r *http.Request) {
	p := s.sessions.persistence()
	if p == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "banco indisponível"})
		return
	}
	limit := deletionsDefaultLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit inválido"})
			return
		}
		limit = min(n, deletionsMaxLimit)
	}
	list, err := p.listDeletions(r.Context(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deletions": list})
}

// PUT /api/sessions/{sid}/protected {protected: bool}
func (s *server) handleSetProtected(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionByID(w, r.PathValue("sid"))
	if sess == nil {
		return
	}
	var b struct {
		Protected *bool `json:"protected"`
	}
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Protected == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "protected required"})
		return
	}
	m := s.sessions
	p := m.persistence()
	if p == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "banco indisponível"})
		return
	}
	if err := p.setProtected(r.Context(), sess.id, *b.Protected); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	sess.protected.Store(*b.Protected)
	if *b.Protected {
		m.dropOrphanMark(r.Context(), sess, "sessão protegida")
	}
	m.log.Info("sessão: proteção contra limpeza automática alterada",
		"session", sess.id, "name", sess.displayName(), "protected", *b.Protected)
	if m.broker != nil {
		m.broker.emitSessionList(m.infos())
	}
	writeJSON(w, http.StatusOK, map[string]bool{"protected": *b.Protected})
}

// deleteOriginFromRequest descreve quem pediu o apagamento pela API: tipo de
// chave (nunca a chave), IP (X-Forwarded-For ou o endereço da conexão) e User-Agent.
func deleteOriginFromRequest(r *http.Request) deleteOrigin {
	got := requestAPIKey(r)
	master := os.Getenv("WACALLS_API_KEY")
	widget := os.Getenv("WACALLS_WIDGET_KEY")
	var key string
	switch {
	case r.Header.Get("X-Client-Id") == "mcp":
		key = "mcp"
	case master == "":
		key = "no_auth"
	case got == master:
		key = "master_key"
	case widget != "" && got == widget:
		key = "widget_key"
	default:
		if _, ok := parseWidgetToken(got); ok {
			key = "widget_token"
		} else {
			key = "unknown"
		}
	}
	ip := r.RemoteAddr
	if h, _, err := net.SplitHostPort(ip); err == nil {
		ip = h
	}
	if xff := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); xff != "" {
		ip = xff
	}
	ua := r.UserAgent()
	if len(ua) > 200 {
		ua = ua[:200]
	}
	return deleteOrigin{Kind: originAPI, Detail: fmt.Sprintf("key=%s ip=%s ua=%q", key, ip, ua)}
}
