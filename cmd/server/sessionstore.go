package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
)

type sessionRow struct {
	ID                  string
	Name                string
	JID                 string
	LastJID             string
	Webhook             string
	WebhookSecret       string
	WebhookEvents       string // CSV dos tipos de evento; vazio = todos
	WebhookIgnoreGroups bool   // não entrega eventos de grupo no webhook
	Webhooks            string // JSON []WebhookTarget; vazio = só o webhook legado (colunas acima)
	Chatwoot            string
	Recording           bool
	Proxy               string
	SIPUser             string
	SIPPass             string
	// Modelo 2 (UAC): esta sessão se REGISTRA num PBX externo.
	SIPExtEnabled bool
	SIPExtHost    string
	SIPExtPort    int
	SIPExtUser    string
	SIPExtPass    string
	SIPExtDest    string // ramal/número no PBX p/ tocar chamadas recebidas do WhatsApp (opcional)
	SIPExtProxy   string // outbound proxy (host[:porta]); vazio = usa host
	SIPExtOpts    string // JSON de sipAgentOpts (modo do INVITE entrante)
	Options       string // JSON de sessionOptions (ler automático, sempre online)
	Protected     bool   // protegida: a limpeza automática nunca a desvincula nem a apaga
}

type sessionStore struct{ db *sql.DB }

// newSessionStore cria a tabela de config das sessões no banco PRINCIPAL.
// (O store do whatsmeow de cada sessão fica em um banco separado — ver db.go.)
func newSessionStore(ctx context.Context, db *sql.DB) (*sessionStore, error) {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS sessions (
		id         TEXT PRIMARY KEY,
		name       TEXT NOT NULL,
		jid        TEXT,
		webhook    TEXT,
		chatwoot   TEXT,
		sip_user   TEXT,
		sip_pass   TEXT,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`)
	if err != nil {
		return nil, err
	}
	// migração p/ bancos antigos (Postgres aceita IF NOT EXISTS no ADD COLUMN)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS webhook TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS webhook_secret TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS webhook_events TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS webhook_ignore_groups BOOLEAN NOT NULL DEFAULT false`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS webhooks TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS chatwoot TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_user TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_pass TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS created_at TIMESTAMPTZ NOT NULL DEFAULT now()`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS recording BOOLEAN NOT NULL DEFAULT false`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS proxy TEXT`)
	// último número conectado — sobrevive à desconexão p/ o painel exibir "último número"
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS last_jid TEXT`)
	// Modelo 2 (SIP UAC): registrar esta sessão num PBX externo.
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_ext_enabled BOOLEAN NOT NULL DEFAULT false`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_ext_host TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_ext_port INT NOT NULL DEFAULT 5060`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_ext_user TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_ext_pass TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_ext_dest TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_ext_proxy TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sip_ext_opts TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS options TEXT`)
	_, _ = db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS protected BOOLEAN NOT NULL DEFAULT false`)

	// Histórico de mensagens (para as rotas de chats/messages).
	// O whatsmeow não persiste histórico; guardamos aqui o que passa pela sessão.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS messages (
		session_id TEXT NOT NULL,
		chat_jid   TEXT NOT NULL,
		sender_jid TEXT NOT NULL,
		msg_id     TEXT NOT NULL,
		from_me    BOOLEAN NOT NULL,
		ts         BIGINT NOT NULL,
		type       TEXT NOT NULL,
		body       TEXT,
		raw        JSONB,
		PRIMARY KEY (session_id, chat_jid, msg_id)
	)`); err != nil {
		return nil, err
	}
	_, _ = db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS messages_chat_ts ON messages (session_id, chat_jid, ts DESC)`)
	_, _ = db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS messages_session_ts ON messages (session_id, ts DESC)`)

	// Mensagens agendadas (send_at). A mensagem já vem montada (mídia já subida) e
	// serializada em protojson; o worker (scheduled.go) envia na hora marcada.
	// Sobrevive a restart.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS scheduled_messages (
		id         BIGSERIAL PRIMARY KEY,
		session_id TEXT NOT NULL,
		to_jid     TEXT NOT NULL,
		msg        JSONB NOT NULL,
		send_at    BIGINT NOT NULL,
		status     TEXT NOT NULL DEFAULT 'pending',
		last_error TEXT,
		created_at BIGINT NOT NULL
	)`); err != nil {
		return nil, err
	}
	_, _ = db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS scheduled_due ON scheduled_messages (status, send_at)`)

	// Fila de reentrega das entradas do Chatwoot (ver chatwoot_outbox.go). Sobrevive
	// a restart do AstraCalls: se o Chatwoot cai, a mensagem fica aqui e é reentregue
	// com backoff em vez de se perder.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS chatwoot_outbox (
		id         BIGSERIAL PRIMARY KEY,
		session_id TEXT NOT NULL,
		source_id  TEXT NOT NULL,
		payload    JSONB NOT NULL,
		attempts   INT NOT NULL DEFAULT 0,
		next_at    BIGINT NOT NULL,
		created_at BIGINT NOT NULL,
		last_error TEXT,
		dead       BOOLEAN NOT NULL DEFAULT false,
		UNIQUE (session_id, source_id)
	)`); err != nil {
		return nil, err
	}
	_, _ = db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS chatwoot_outbox_due ON chatwoot_outbox (dead, next_at)`)

	// Elo mensagem do WhatsApp <-> mensagem do Chatwoot (ver chatwoot_receipts.go):
	// recibos entregue/lida e proteção do "Reenviar" sobrevivem a restart.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS chatwoot_msg_refs (
		session_id TEXT NOT NULL,
		wa_id      TEXT NOT NULL,
		conv_id    INT NOT NULL,
		cw_msg_id  INT NOT NULL,
		created_at BIGINT NOT NULL,
		PRIMARY KEY (session_id, wa_id)
	)`); err != nil {
		return nil, err
	}
	_, _ = db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS chatwoot_msg_refs_cw ON chatwoot_msg_refs (session_id, cw_msg_id)`)
	_, _ = db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS chatwoot_msg_refs_age ON chatwoot_msg_refs (created_at)`)

	// Chaves MCP por sessão (ver mcpkeys.go); só o hash da chave fica salvo.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS mcp_keys (
		id           TEXT PRIMARY KEY,
		session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		name         TEXT NOT NULL DEFAULT '',
		key_hash     TEXT NOT NULL UNIQUE,
		prefix       TEXT NOT NULL,
		read_only    BOOLEAN NOT NULL DEFAULT false,
		created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
		last_used_at TIMESTAMPTZ
	)`); err != nil {
		return nil, err
	}

	// Chaves MCP de administrador (Configurações gerais): todas as sessões. Mesma
	// forma de mcp_keys, sem sessão (ver settings_global.go).
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS mcp_admin_keys (
		id           TEXT PRIMARY KEY,
		name         TEXT NOT NULL DEFAULT '',
		key_hash     TEXT NOT NULL UNIQUE,
		prefix       TEXT NOT NULL,
		read_only    BOOLEAN NOT NULL DEFAULT false,
		created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
		last_used_at TIMESTAMPTZ
	)`); err != nil {
		return nil, err
	}

	// Inbox de cada sessão no Chatwoot (ver chatwoot_orphan.go): se já foi vista
	// existindo e, se foi excluída, desde quando (para apagar a sessão após 24 h).
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS chatwoot_inbox_watch (
		session_id   TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
		cfg_key      TEXT NOT NULL,
		seen         BOOLEAN NOT NULL DEFAULT false,
		orphan_since BIGINT
	)`); err != nil {
		return nil, err
	}

	// Configurações globais do CallFull (chave/valor): ver cleanup_settings.go.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS callfull_settings (
		key        TEXT PRIMARY KEY,
		value      JSONB NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`); err != nil {
		return nil, err
	}

	// Registro de sessões apagadas, com a origem. Sem chave estrangeira: a linha
	// sobrevive ao apagamento da sessão.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS session_deletions (
		id         BIGSERIAL PRIMARY KEY,
		session_id TEXT NOT NULL,
		name       TEXT,
		jid        TEXT,
		origin     TEXT NOT NULL,
		detail     TEXT,
		deleted_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`); err != nil {
		return nil, err
	}

	return &sessionStore{db: db}, nil
}

// genSIPCredential gera um token hex aleatório para usuário/senha SIP.
func genSIPCredential(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// generateRandomString devolve uma string hex aleatória com n caracteres.
func generateRandomString(n int) string {
	b := make([]byte, (n+1)/2)
	rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

func newSessionID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *sessionStore) list(ctx context.Context) ([]sessionRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, COALESCE(jid, ''), COALESCE(last_jid, ''), COALESCE(webhook, ''), COALESCE(webhook_secret, ''), COALESCE(webhook_events, ''), COALESCE(webhook_ignore_groups, false), COALESCE(webhooks, ''), COALESCE(chatwoot, ''), COALESCE(recording, false), COALESCE(proxy, ''), COALESCE(sip_user, ''), COALESCE(sip_pass, ''), COALESCE(sip_ext_enabled, false), COALESCE(sip_ext_host, ''), COALESCE(sip_ext_port, 5060), COALESCE(sip_ext_user, ''), COALESCE(sip_ext_pass, ''), COALESCE(sip_ext_dest, ''), COALESCE(sip_ext_proxy, ''), COALESCE(sip_ext_opts, ''), COALESCE(options, ''), COALESCE(protected, false) FROM sessions ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionRow
	for rows.Next() {
		var r sessionRow
		if err := rows.Scan(&r.ID, &r.Name, &r.JID, &r.LastJID, &r.Webhook, &r.WebhookSecret, &r.WebhookEvents, &r.WebhookIgnoreGroups, &r.Webhooks, &r.Chatwoot, &r.Recording, &r.Proxy, &r.SIPUser, &r.SIPPass, &r.SIPExtEnabled, &r.SIPExtHost, &r.SIPExtPort, &r.SIPExtUser, &r.SIPExtPass, &r.SIPExtDest, &r.SIPExtProxy, &r.SIPExtOpts, &r.Options, &r.Protected); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// insert cria a sessão já com credenciais SIP geradas e as devolve.
func (s *sessionStore) insert(ctx context.Context, id, name string) (sipUser, sipPass string, err error) {
	sipUser = "wa_" + genSIPCredential(4)
	sipPass = genSIPCredential(12)
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, name, jid, sip_user, sip_pass) VALUES ($1, $2, NULL, $3, $4)`,
		id, name, sipUser, sipPass)
	if err != nil {
		return "", "", err
	}
	return sipUser, sipPass, nil
}

func (s *sessionStore) setSIP(ctx context.Context, id, sipUser, sipPass string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET sip_user = $1, sip_pass = $2 WHERE id = $3`, sipUser, sipPass, id)
	return err
}

// setSIPExt persiste a config do modelo 2 (registro em PBX externo).
func (s *sessionStore) setSIPExt(ctx context.Context, id string, enabled bool, host string, port int, user, pass, dest, proxy string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET sip_ext_enabled = $1, sip_ext_host = $2, sip_ext_port = $3, sip_ext_user = $4, sip_ext_pass = $5, sip_ext_dest = $6, sip_ext_proxy = $7 WHERE id = $8`,
		enabled, host, port, user, pass, dest, proxy, id)
	return err
}

// setSIPAgent persiste as opções do modo agente (JSON) da sessão.
func (s *sessionStore) setSIPAgent(ctx context.Context, id, opts string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET sip_ext_opts = $1 WHERE id = $2`, opts, id)
	return err
}

func (s *sessionStore) setJID(ctx context.Context, id, jid string) error {
	// ao conectar (jid != ''), atualiza também o last_jid; ao desconectar (jid=''),
	// preserva o last_jid para o painel mostrar o último número.
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET jid = $1, last_jid = CASE WHEN $1 <> '' THEN $1 ELSE last_jid END WHERE id = $2`, jid, id)
	return err
}

// setWebhooks grava a lista de webhooks (JSON) e espelha o "default" nas colunas
// legadas (assim uma imagem antiga ainda acha o webhook principal).
func (s *sessionStore) setWebhooks(ctx context.Context, id, listJSON, url, secret, events string, ignoreGroups bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET webhooks = $1, webhook = $2, webhook_secret = $3, webhook_events = $4, webhook_ignore_groups = $5 WHERE id = $6`, listJSON, url, secret, events, ignoreGroups, id)
	return err
}

func (s *sessionStore) setName(ctx context.Context, id, name string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET name = $1 WHERE id = $2`, name, id)
	return err
}

func (s *sessionStore) setChatwoot(ctx context.Context, id, cfgJSON string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET chatwoot = $1 WHERE id = $2`, cfgJSON, id)
	return err
}

func (s *sessionStore) setRecording(ctx context.Context, id string, on bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET recording = $1 WHERE id = $2`, on, id)
	return err
}

// setOptions persiste as opções da sessão (JSON de sessionOptions).
func (s *sessionStore) setOptions(ctx context.Context, id, opts string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET options = $1 WHERE id = $2`, opts, id)
	return err
}

func (s *sessionStore) setProxy(ctx context.Context, id, proxyURL string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET proxy = $1 WHERE id = $2`, proxyURL, id)
	return err
}

func (s *sessionStore) saveCWRef(ctx context.Context, sessionID, waID string, convID, msgID int, at int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chatwoot_msg_refs (session_id, wa_id, conv_id, cw_msg_id, created_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (session_id, wa_id) DO UPDATE
			SET conv_id = EXCLUDED.conv_id, cw_msg_id = EXCLUDED.cw_msg_id, created_at = EXCLUDED.created_at`,
		sessionID, waID, convID, msgID, at)
	return err
}

func (s *sessionStore) loadCWRef(ctx context.Context, sessionID, waID string) (convID, msgID int, at int64, ok bool) {
	convID, msgID, at, ok, _ = s.findCWRef(ctx, sessionID, waID)
	return
}

// findCWRef é o loadCWRef que distingue "não existe" (found=false, err=nil) de
// erro de BD (err != nil).
func (s *sessionStore) findCWRef(ctx context.Context, sessionID, waID string) (convID, msgID int, at int64, found bool, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT conv_id, cw_msg_id, created_at FROM chatwoot_msg_refs WHERE session_id = $1 AND wa_id = $2`,
		sessionID, waID).Scan(&convID, &msgID, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, false, nil
	}
	return convID, msgID, at, err == nil, err
}

// loadWAByCW devolve o ID da mensagem do WhatsApp ligada à mensagem do Chatwoot.
func (s *sessionStore) loadWAByCW(ctx context.Context, sessionID string, msgID int) (string, bool) {
	var wa string
	err := s.db.QueryRowContext(ctx,
		`SELECT wa_id FROM chatwoot_msg_refs WHERE session_id = $1 AND cw_msg_id = $2 ORDER BY created_at DESC LIMIT 1`,
		sessionID, msgID).Scan(&wa)
	return wa, err == nil && wa != ""
}

func (s *sessionStore) hasCWMsg(ctx context.Context, sessionID string, msgID int) bool {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM chatwoot_msg_refs WHERE session_id = $1 AND cw_msg_id = $2 LIMIT 1`,
		sessionID, msgID).Scan(&one)
	return err == nil
}

func (s *sessionStore) pruneCWRefs(ctx context.Context, before int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM chatwoot_msg_refs WHERE created_at < $1`, before)
	return err
}

func (s *sessionStore) deleteCWRefsForSession(ctx context.Context, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM chatwoot_msg_refs WHERE session_id = $1`, sessionID)
	return err
}

func (s *sessionStore) delete(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = $1`, id)
	return err
}
