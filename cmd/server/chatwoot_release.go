package main

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// Soltar a inbox de uma sessão (o provisioner passou a inbox para outro número).
//
// Nunca podem ficar duas sessões mandando para a mesma inbox. A sessão antiga:
//   - normal: o número é desvinculado e ela entra na espera de exclusão (a mesma
//     marca de órfã da limpeza), então pode ser recuperada durante o prazo;
//   - protegida: não entra na limpeza; só perde a config do Chatwoot (vira um
//     número "só para coletar conversas") e continua vinculada.

// releaseChatwoot devolve "orphaned", "unlinked" ou "none" (sem Chatwoot válido).
func (m *SessionManager) releaseChatwoot(ctx context.Context, s *Session) (string, error) {
	cfg := s.getChatwoot()
	if !cfg.valid() {
		return "none", nil
	}
	if s.protected.Load() {
		m.dropOrphanMark(ctx, s, "sessão protegida liberada da inbox")
		s.setChatwoot(ChatwootConfig{})
		if m.store != nil {
			if err := m.store.setChatwoot(ctx, s.id, ""); err != nil {
				return "", err
			}
		}
		m.log.Warn("chatwoot: sessão protegida solta da inbox (passou para outro número)", "session", s.id, "name", s.displayName(), "inbox", cfg.InboxID)
		return "unlinked", nil
	}
	st := orphanStore(m)
	if st == nil {
		return "", fmt.Errorf("sem banco")
	}
	now := time.Now()
	if err := st.forceInboxOrphan(ctx, s.id, inboxWatchKey(cfg), now.UnixMilli()); err != nil {
		return "", err
	}
	if err := orphanLogout(m, ctx, s.id); err != nil {
		m.log.Warn("chatwoot: desvincular sessão solta falhou", "session", s.id, "err", err)
	}
	m.log.Warn("chatwoot: inbox passou para outro número; sessão antiga marcada para apagar se não for recuperada",
		"session", s.id, "name", s.displayName(), "inbox", cfg.InboxID,
		"purge_at", now.Add(m.cleanupCfg().grace()).Format(time.RFC3339))
	return "orphaned", nil
}

// POST /api/sessions/{sid}/chatwoot/release
func (s *server) handleReleaseChatwoot(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionByID(w, r.PathValue("sid"))
	if sess == nil {
		return
	}
	mode, err := s.sessions.releaseChatwoot(r.Context(), sess)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := map[string]any{"released": mode}
	if mode == "orphaned" {
		out["purgeAt"] = time.Now().Add(s.sessions.cleanupCfg().grace()).UnixMilli()
	}
	writeJSON(w, http.StatusOK, out)
}

// deliveryProblem: entregas ao Chatwoot que seguem falhando (3 tentativas ou
// mais, ou desistidas): token inválido, webhook ausente, inbox que não responde.
func (s *sessionStore) deliveryProblem(ctx context.Context, sid string) (bool, string) {
	var n int
	var last string
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(last_error), '') FROM chatwoot_outbox
		WHERE session_id = $1 AND (dead OR attempts >= 3)`, sid).Scan(&n, &last)
	if err != nil || n == 0 {
		return false, ""
	}
	if len(last) > 200 {
		last = last[:200]
	}
	return true, last
}
