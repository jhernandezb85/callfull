package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "modernc.org/sqlite"
)

// restoreHarness: Restore com um banco do whatsmeow em SQLite. m.store e m.db ficam
// nil de propósito: qualquer chamada a store.delete ou dropSessionDB derruba o teste.
func restoreHarness(t *testing.T, rows []sessionRow) *SessionManager {
	t.Helper()
	dir := t.TempDir()
	m := &SessionManager{
		appCtx: context.Background(), broker: &Broker{}, waLogger: waLog.Noop, log: slog.Default(),
		sessions: map[string]*Session{},
	}
	m.listRows = func(context.Context) ([]sessionRow, error) { return rows, nil }
	m.openContainer = func(ctx context.Context, id string) (*sqlstore.Container, *sql.DB, error) {
		db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, id+".db"))+"?_pragma=foreign_keys(1)")
		if err != nil {
			return nil, nil, err
		}
		db.SetMaxOpenConns(1)
		c := sqlstore.NewWithDB(db, "sqlite3", waLog.Noop)
		if err := c.Upgrade(ctx); err != nil {
			return nil, nil, err
		}
		return c, db, nil
	}
	return m
}

func chatwootJSON(t *testing.T) string {
	b, _ := json.Marshal(ChatwootConfig{URL: "http://cw", AccountID: 1, AccountToken: "t", InboxID: 9})
	return string(b)
}

func TestRestoreKeepsUnlinkedSessions(t *testing.T) {
	cw := chatwootJSON(t)
	base := func(id, jid string) sessionRow {
		return sessionRow{ID: id, Name: "Nombre " + id, JID: jid, LastJID: "5199999@s.whatsapp.net", SIPUser: "u", SIPPass: "p",
			Chatwoot: cw, Webhook: "http://hook", Protected: true}
	}
	rows := []sessionRow{
		base("empty", ""),                       // Logout deja jid vacío / nunca vinculada
		base("nodevice", "5199999:1@s.whatsapp.net"), // el celular desvinculó: el store no tiene dispositivo
		base("badjid", "%%%no-es-jid"),
	}
	m := restoreHarness(t, rows)
	if err := m.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, r := range rows {
			if s, ok := m.Get(r.ID); ok {
				_ = s.waDB.Close()
			}
		}
	})
	for _, r := range rows {
		s, ok := m.Get(r.ID)
		if !ok {
			t.Fatalf("%s: la sesión debe seguir registrada", r.ID)
		}
		if s.displayName() != r.Name || s.lastJID != r.LastJID {
			t.Fatalf("%s: conserva nombre y last_jid: %q %q", r.ID, s.displayName(), s.lastJID)
		}
		if cfg := s.getChatwoot(); !cfg.valid() || cfg.InboxID != 9 {
			t.Fatalf("%s: conserva el Chatwoot: %+v", r.ID, cfg)
		}
		if !s.protected.Load() {
			t.Fatalf("%s: conserva la protección", r.ID)
		}
		if st := s.auth.State; st != "logged_out" || s.auth.Paired {
			t.Fatalf("%s: debe quedar logged_out, está %q", r.ID, st)
		}
		// Listo para vincular de nuevo: Pair solo exige client.Store.ID == nil y usa
		// waContainer.NewDevice(). (No se llama a Pair: abriría una conexión real a WhatsApp.)
		if s.client.Store.ID != nil || s.waContainer == nil || s.waContainer.NewDevice() == nil {
			t.Fatalf("%s: debe poder volver a vincularse", r.ID)
		}
	}
	if got := len(m.infos()); got != 3 {
		t.Fatalf("las 3 aparecen en el panel: %d", got)
	}
}

func TestRestoreDatabaseOpenErrorKeepsRow(t *testing.T) {
	m := restoreHarness(t, []sessionRow{{ID: "x", Name: "X", SIPUser: "u"}})
	m.openContainer = func(context.Context, string) (*sqlstore.Container, *sql.DB, error) {
		return nil, nil, fmt.Errorf("db caída")
	}
	if err := m.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Get("x"); ok {
		t.Fatal("sin banco no se registra, pero tampoco se borra (m.store/m.db nil: borrar habría fallado)")
	}
}
