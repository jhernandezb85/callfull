package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Inbox excluída no Chatwoot -> número desvinculado; sessão apagada depois do
// prazo configurado.
//
// Valores configuráveis (Configurações → "Limpieza de números", tabela
// callfull_settings; ver cleanup_settings.go), com o padrão entre parênteses:
//   - orphan_cleanup_enabled (true): false = não desvincula nem apaga nada;
//   - orphan_grace_hours (720 = 30 dias; 24–2160): espera entre desvincular e apagar;
//   - orphan_sweep_hours (12; 1–48): de quanto em quanto se conferem as inboxes;
//   - orphan_logout (true): desvincula o número ao detectar a inbox excluída; se
//     false, só marca e apaga ao vencer o prazo.
//
// O Chatwoot não avisa quando uma inbox é excluída. O AstraCalls confere:
//   - na hora, quando uma entrega ao Chatwoot falha (no máximo 1x a cada 30 min
//     por sessão), e
//   - de reserva, a cada orphan_sweep_hours, para números sem movimento.
//
// Só um 404 conta (rede, 5xx, 401 não), confirmado por uma segunda consulta
// alguns minutos depois, e só para inboxes que o AstraCalls JÁ VIU existir (uma
// sessão com config antiga nunca é tocada). Confirmado: desvincula o número do
// WhatsApp (para de receber e de gerar erros) e marca a sessão como órfã. A
// sessão (config, chaves, histórico) fica esperando orphan_grace_hours: se nesse
// tempo for religada a uma inbox nova (provisioner → "Recuperar", com QR), segue
// igual. Passado o prazo, é apagada por completo. Tudo fica no banco: sobrevive
// a restart.
//
// NUNCA entram na limpeza: sessões protegidas (sessions.protected) e sessões sem
// config de Chatwoot válida (números só para coletar conversas). Se uma sessão já
// marcada órfã fica protegida ou perde o Chatwoot, a marca é limpa e ela não é
// apagada. Cada apagamento fica em session_deletions com a origem.
//
// Recuperar = ligar a sessão a outra inbox E vincular o número de novo (QR). O
// prazo só para quando o número volta a conectar: trocar a inbox sem escanear o
// QR (recuperação começada e abandonada) não salva a sessão.

var (
	orphanPurgeEvery   = time.Hour // só consulta o banco local
	orphanConfirmAfter = 3 * time.Minute
	orphanSoonEvery    = 30 * time.Minute
)

// inboxExists: (true, nil) existe; (false, nil) o Chatwoot respondeu 404; erro
// quando não deu para saber.
func (c ChatwootConfig) inboxExists() (bool, error) {
	_, code, err := c.req(http.MethodGet, fmt.Sprintf("/inboxes/%d", c.InboxID), nil)
	if err != nil {
		return false, err
	}
	switch {
	case code == http.StatusNotFound:
		return false, nil
	case code >= 200 && code < 300:
		return true, nil
	default:
		return false, fmt.Errorf("inbox http %d", code)
	}
}

func inboxWatchKey(c ChatwootConfig) string {
	return fmt.Sprintf("%s|%d|%d", c.URL, c.AccountID, c.InboxID)
}

// ---------- banco ----------

type inboxWatch struct {
	key         string
	seen        bool
	orphanSince int64 // ms; 0 = não órfã
}

func (st *sessionStore) getInboxWatch(ctx context.Context, sid string) (inboxWatch, bool) {
	var w inboxWatch
	var since sql.NullInt64
	err := st.db.QueryRowContext(ctx, `SELECT cfg_key, seen, orphan_since FROM chatwoot_inbox_watch WHERE session_id = $1`, sid).
		Scan(&w.key, &w.seen, &since)
	if err != nil {
		return inboxWatch{}, false
	}
	w.orphanSince = since.Int64
	return w, true
}

// setInboxSeen marca a inbox como vista. Não mexe no prazo de exclusão: uma
// sessão órfã religada a uma inbox nova continua órfã até o número reconectar.
func (st *sessionStore) setInboxSeen(ctx context.Context, sid, key string) error {
	_, err := st.db.ExecContext(ctx, `INSERT INTO chatwoot_inbox_watch (session_id, cfg_key, seen, orphan_since)
		VALUES ($1, $2, true, NULL)
		ON CONFLICT (session_id) DO UPDATE SET cfg_key = EXCLUDED.cfg_key, seen = true`, sid, key)
	return err
}

// clearInboxOrphan tira a sessão da espera de exclusão (o número reconectou).
func (st *sessionStore) clearInboxOrphan(ctx context.Context, sid string) error {
	_, err := st.db.ExecContext(ctx, `UPDATE chatwoot_inbox_watch SET orphan_since = NULL WHERE session_id = $1`, sid)
	return err
}

func (st *sessionStore) setInboxOrphan(ctx context.Context, sid, key string, since int64) error {
	_, err := st.db.ExecContext(ctx, `UPDATE chatwoot_inbox_watch SET orphan_since = $3
		WHERE session_id = $1 AND cfg_key = $2 AND seen`, sid, key, since)
	return err
}

// resetInboxWatch: a sessão foi ligada a outra inbox. A nova inbox ainda não foi
// vista; o prazo de exclusão (se órfã) continua até o número reconectar.
func (st *sessionStore) resetInboxWatch(ctx context.Context, sid, key string) error {
	_, err := st.db.ExecContext(ctx, `INSERT INTO chatwoot_inbox_watch (session_id, cfg_key, seen, orphan_since)
		VALUES ($1, $2, false, NULL)
		ON CONFLICT (session_id) DO UPDATE SET cfg_key = EXCLUDED.cfg_key, seen = false`, sid, key)
	return err
}

// forceInboxOrphan marca a sessão como órfã agora, sem esperar o 404 da inbox
// (a inbox foi passada para outro número: ver releaseChatwoot).
func (st *sessionStore) forceInboxOrphan(ctx context.Context, sid, key string, since int64) error {
	_, err := st.db.ExecContext(ctx, `INSERT INTO chatwoot_inbox_watch (session_id, cfg_key, seen, orphan_since)
		VALUES ($1, $2, true, $3)
		ON CONFLICT (session_id) DO UPDATE SET cfg_key = EXCLUDED.cfg_key, seen = true, orphan_since = EXCLUDED.orphan_since`, sid, key, since)
	return err
}

func (st *sessionStore) orphansBefore(ctx context.Context, before int64) ([]string, error) {
	rows, err := st.db.QueryContext(ctx, `SELECT session_id FROM chatwoot_inbox_watch
		WHERE orphan_since IS NOT NULL AND orphan_since < $1`, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// orphanRow é uma sessão em espera (para o provisioner oferecer "Recuperar").
type orphanRow struct {
	SessionID   string `json:"sessionId"`
	Name        string `json:"name"`
	Phone       string `json:"phone"`
	ChatwootURL string `json:"chatwootUrl"`
	AccountID   int    `json:"accountId"`
	OrphanSince int64  `json:"orphanSince"`
	PurgeAt     int64  `json:"purgeAt"`
}

func (st *sessionStore) listOrphans(ctx context.Context) (map[string]int64, error) {
	rows, err := st.db.QueryContext(ctx, `SELECT session_id, orphan_since FROM chatwoot_inbox_watch WHERE orphan_since IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var since int64
		if rows.Scan(&id, &since) == nil {
			out[id] = since
		}
	}
	return out, rows.Err()
}

// inboxWatchStore: o que a verificação usa do banco (trocável nos testes).
type inboxWatchStore interface {
	getInboxWatch(ctx context.Context, sid string) (inboxWatch, bool)
	setInboxSeen(ctx context.Context, sid, key string) error
	setInboxOrphan(ctx context.Context, sid, key string, since int64) error
	clearInboxOrphan(ctx context.Context, sid string) error
	orphansBefore(ctx context.Context, before int64) ([]string, error)
	forceInboxOrphan(ctx context.Context, sid, key string, since int64) error
}

var orphanStore = func(m *SessionManager) inboxWatchStore {
	if m.store == nil {
		return nil
	}
	return m.store
}

// ---------- verificação ----------

var (
	soonMu   sync.Mutex
	soonLast = map[string]time.Time{}
)

// inboxCheckSoon: uma entrega ao Chatwoot falhou — confere se a inbox ainda
// existe (no máximo 1x a cada orphanSoonEvery por sessão).
func (s *Session) inboxCheckSoon() {
	soonMu.Lock()
	if t, ok := soonLast[s.id]; ok && time.Since(t) < orphanSoonEvery {
		soonMu.Unlock()
		return
	}
	soonLast[s.id] = time.Now()
	soonMu.Unlock()
	if s.mgr != nil {
		go s.mgr.checkInbox(s.mgr.appCtx, s)
	}
}

// trocáveis nos testes
var (
	orphanSleep  func(ctx context.Context, d time.Duration) bool
	orphanLogout func(m *SessionManager, ctx context.Context, id string) error
	orphanDelete func(m *SessionManager, ctx context.Context, id string, origin deleteOrigin) error
	// orphanLinked: o número está vinculado (pareado) de novo.
	orphanLinked func(s *Session) bool
)

func init() { // em init() para não criar ciclo de inicialização com os métodos
	orphanSleep = sleepCtx
	orphanLogout = func(m *SessionManager, ctx context.Context, id string) error { return m.Logout(ctx, id) }
	orphanDelete = func(m *SessionManager, ctx context.Context, id string, origin deleteOrigin) error {
		return m.Delete(ctx, id, origin)
	}
	orphanLinked = func(s *Session) bool {
		return s.client != nil && s.client.Store != nil && s.client.Store.ID != nil
	}
}

// orphanRelinked: o número voltou a conectar (QR escaneado). Se a sessão estava
// órfã, sai da espera de exclusão: foi recuperada.
func (s *Session) orphanRelinked(ctx context.Context) {
	if s.mgr == nil {
		return
	}
	st := orphanStore(s.mgr)
	if st == nil {
		return
	}
	if w, ok := st.getInboxWatch(ctx, s.id); ok && w.orphanSince != 0 {
		if err := st.clearInboxOrphan(ctx, s.id); err == nil {
			s.log.Info("chatwoot: sessão órfã recuperada (número vinculado de novo)", "session", s.id)
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// dropOrphanMark tira a sessão da espera de exclusão (protegida, sem Chatwoot...).
func (m *SessionManager) dropOrphanMark(ctx context.Context, s *Session, why string) {
	st := orphanStore(m)
	if st == nil {
		return
	}
	if w, ok := st.getInboxWatch(ctx, s.id); ok && w.orphanSince != 0 {
		if err := st.clearInboxOrphan(ctx, s.id); err == nil {
			m.log.Info("chatwoot: marca de sessão órfã removida; não será apagada", "session", s.id, "name", s.displayName(), "motivo", why)
		}
	}
}

// cleanable: a limpeza pode tocar nesta sessão (não protegida e com Chatwoot).
func (s *Session) cleanable() bool {
	return !s.protected.Load() && s.getChatwoot().valid()
}

// sessionPhone: número da sessão (o atual ou o último conectado), "" se não houver.
func sessionPhone(s *Session) string {
	jid := ""
	if s.client != nil && s.client.Store != nil && s.client.Store.ID != nil {
		jid = s.client.Store.ID.String()
	}
	if jid == "" {
		s.mu.Lock()
		jid = s.lastJID
		s.mu.Unlock()
	}
	return phoneFromJIDString(jid)
}

// checkInbox confere a inbox de uma sessão e, se ela foi excluída (404
// confirmado, e já vista existindo), desvincula o número e marca como órfã.
func (m *SessionManager) checkInbox(ctx context.Context, s *Session) {
	st := orphanStore(m)
	if st == nil {
		return
	}
	cfg := s.getChatwoot()
	if !cfg.valid() {
		m.dropOrphanMark(ctx, s, "sem Chatwoot")
		return // sem Chatwoot: nunca entra na limpeza
	}
	if s.protected.Load() {
		m.dropOrphanMark(ctx, s, "sessão protegida")
		return
	}
	key := inboxWatchKey(cfg)
	ok, err := cfg.inboxExists()
	if err != nil {
		return
	}
	if ok {
		w, found := st.getInboxWatch(ctx, s.id)
		if !found || !w.seen || w.key != key || w.orphanSince != 0 {
			_ = st.setInboxSeen(ctx, s.id, key)
		}
		if found && w.orphanSince != 0 && w.key == key && orphanLinked(s) {
			// a inbox existe e o número segue vinculado: nunca saiu do ar (orphan_logout
			// desligado) ou voltou; não há o que apagar.
			if err := st.clearInboxOrphan(ctx, s.id); err == nil {
				s.log.Info("chatwoot: sessão órfã recuperada (inbox existe e o número segue vinculado)", "session", s.id)
			}
		}
		return
	}
	cs := m.cleanupCfg()
	if !cs.Enabled {
		return // limpeza desligada: não toca em nada
	}
	w, found := st.getInboxWatch(ctx, s.id)
	if !found || !w.seen || w.key != key || w.orphanSince != 0 {
		return // nunca vista (config antiga) ou já órfã
	}
	// confirma alguns minutos depois (não reage a um 404 passageiro)
	if !orphanSleep(ctx, orphanConfirmAfter) {
		return
	}
	if cfg2 := s.getChatwoot(); inboxWatchKey(cfg2) != key {
		return // foi religada a outra inbox nesse meio-tempo
	}
	if !s.cleanable() {
		return // foi protegida ou perdeu o Chatwoot nesse meio-tempo
	}
	cs = m.cleanupCfg() // pode ter mudado durante a espera
	if !cs.Enabled {
		return
	}
	if ok, err := cfg.inboxExists(); err != nil || ok {
		return
	}
	now := time.Now()
	if err := st.setInboxOrphan(ctx, s.id, key, now.UnixMilli()); err != nil {
		m.log.Error("chatwoot: marcar sessão órfã falhou", "session", s.id, "err", err)
		return
	}
	m.log.Warn("chatwoot: inbox excluída no Chatwoot; sessão marcada para apagar se não for recuperada",
		"session", s.id, "name", s.displayName(), "phone", sessionPhone(s), "inbox", cfg.InboxID,
		"purge_at", now.Add(cs.grace()).Format(time.RFC3339), "grace_hours", cs.GraceHours, "logout", cs.Logout)
	if !cs.Logout {
		return // só marca; o número segue vinculado até vencer o prazo
	}
	if err := orphanLogout(m, ctx, s.id); err != nil {
		m.log.Warn("chatwoot: desvincular sessão órfã falhou", "session", s.id, "err", err)
	}
}

// purgeOrphans apaga as sessões órfãs há mais do prazo configurado.
func (m *SessionManager) purgeOrphans(ctx context.Context) {
	st := orphanStore(m)
	if st == nil {
		return
	}
	cs := m.cleanupCfg()
	if !cs.Enabled {
		return
	}
	ids, err := st.orphansBefore(ctx, time.Now().Add(-cs.grace()).UnixMilli())
	if err != nil {
		return
	}
	for _, id := range ids {
		s, ok := m.Get(id)
		if !ok {
			continue
		}
		if s.protected.Load() {
			m.dropOrphanMark(ctx, s, "sessão protegida")
			continue
		}
		cfg := s.getChatwoot()
		if !cfg.valid() {
			m.dropOrphanMark(ctx, s, "sem Chatwoot")
			continue
		}
		if orphanLinked(s) {
			if cs.Logout {
				// vinculado de novo (recuperada) mas a marca ficou: limpa e não apaga
				_ = st.clearInboxOrphan(ctx, id)
				continue
			}
			// orphan_logout desligado: o número segue vinculado de propósito. Só apaga
			// se a inbox continua excluída (404); se voltou a existir, foi recuperada.
			exists, err := cfg.inboxExists()
			if err != nil {
				continue
			}
			if exists {
				_ = st.clearInboxOrphan(ctx, id)
				continue
			}
		}
		since := int64(0)
		if w, ok := st.getInboxWatch(ctx, id); ok {
			since = w.orphanSince
		}
		origin := deleteOrigin{Kind: originOrphanCleanup, Detail: fmt.Sprintf(
			"inbox=%d chatwoot=%s account=%d orphan_since=%s grace_hours=%d",
			cfg.InboxID, cfg.URL, cfg.AccountID, time.UnixMilli(since).UTC().Format(time.RFC3339), cs.GraceHours)}
		m.log.Warn("chatwoot: sessão órfã passou do prazo; apagando",
			"session", id, "name", s.displayName(), "phone", sessionPhone(s), "inbox", cfg.InboxID, "grace_hours", cs.GraceHours)
		if err := orphanDelete(m, ctx, id, origin); err != nil {
			m.log.Error("chatwoot: apagar sessão órfã falhou", "session", id, "err", err)
		}
	}
}

func (m *SessionManager) runOrphanInboxCheck(ctx context.Context) {
	m.loadCleanup(ctx)
	sweep := time.NewTicker(m.cleanupCfg().sweep())
	purge := time.NewTicker(orphanPurgeEvery)
	defer sweep.Stop()
	defer purge.Stop()
	changed := m.cleanup.notify()
	// ao subir: registra as inboxes que existem (sem esperar o intervalo) e limpa vencidas
	m.sweepInboxes(ctx)
	m.purgeOrphans(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			sweep.Reset(m.cleanupCfg().sweep()) // configuração salva: reprograma sem reiniciar
		case <-sweep.C:
			m.sweepInboxes(ctx)
		case <-purge.C:
			m.purgeOrphans(ctx)
		}
	}
}

func (m *SessionManager) sweepInboxes(ctx context.Context) {
	m.mu.RLock()
	list := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.RUnlock()
	for _, s := range list {
		go m.checkInbox(ctx, s)
	}
}

// GET /api/orphans — sessões em espera (inbox excluída), com prazo de exclusão.
func (s *server) handleListOrphans(w http.ResponseWriter, r *http.Request) {
	m := s.sessions
	orphans, err := m.store.listOrphans(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	infos := map[string]SessionInfo{}
	for _, in := range m.infos() {
		infos[in.ID] = in
	}
	out := []orphanRow{}
	for id, since := range orphans {
		sess, ok := m.Get(id)
		if !ok {
			continue
		}
		cfg := sess.getChatwoot()
		in := infos[id]
		jid := in.JID
		if jid == "" {
			jid = in.LastJID
		}
		out = append(out, orphanRow{
			SessionID: id, Name: in.Name, Phone: phoneFromJIDString(jid),
			ChatwootURL: cfg.URL, AccountID: cfg.AccountID,
			OrphanSince: since, PurgeAt: since + m.cleanupCfg().grace().Milliseconds(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"orphans": out})
}

func phoneFromJIDString(jid string) string {
	for i, c := range jid {
		if c == ':' || c == '@' {
			return jid[:i]
		}
	}
	return jid
}
