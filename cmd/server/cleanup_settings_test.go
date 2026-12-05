package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePersist: cleanupPersist em memória.
type fakePersist struct {
	mu        sync.Mutex
	cfg       cleanupSettings
	saved     bool
	deletions []deletionRecord
	protected map[string]bool
}

func newFakePersist() *fakePersist {
	return &fakePersist{cfg: defaultCleanup, protected: map[string]bool{}}
}

func (f *fakePersist) loadCleanupSettings(context.Context) (cleanupSettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfg, nil
}
func (f *fakePersist) saveCleanupSettings(_ context.Context, c cleanupSettings) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg, f.saved = c, true
	return nil
}
func (f *fakePersist) insertDeletion(_ context.Context, r deletionRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.ID = int64(len(f.deletions) + 1)
	r.DeletedAt = time.Now().UnixMilli()
	f.deletions = append([]deletionRecord{r}, f.deletions...)
	return nil
}
func (f *fakePersist) listDeletions(_ context.Context, limit int) ([]deletionRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.deletions
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (f *fakePersist) setProtected(_ context.Context, sid string, v bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.protected[sid] = v
	return nil
}

func newCleanupServer(t *testing.T) (*server, *fakePersist, *orphanHarness) {
	h := newOrphanHarness(t)
	fp := newFakePersist()
	h.m.persist = fp
	h.m.cleanup = cleanupHolder{} // sem valores carregados: vale o padrão
	return &server{sessions: h.m, log: slog.Default()}, fp, h
}

func doReq(h http.HandlerFunc, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.SetPathValue("sid", "orph")
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func TestCleanupDefaultsWithoutRow(t *testing.T) {
	var h cleanupHolder
	got := h.get()
	if !got.Enabled || got.GraceHours != 720 || got.SweepHours != 12 || !got.Logout {
		t.Fatalf("padrão inesperado: %+v", got)
	}
	if got.grace() != 720*time.Hour || got.sweep() != 12*time.Hour {
		t.Fatalf("durações: %v %v", got.grace(), got.sweep())
	}
}

func TestCleanupPutAppliesWithoutRestart(t *testing.T) {
	srv, fp, h := newCleanupServer(t)
	changed := h.m.cleanup.notify()
	rec := doReq(srv.handlePutCleanup, "PUT", "/api/settings/cleanup", `{"orphan_grace_hours":48,"orphan_sweep_hours":2,"orphan_logout":false}`)
	if rec.Code != 200 {
		t.Fatalf("PUT válido: %d %s", rec.Code, rec.Body)
	}
	got := h.m.cleanupCfg()
	if got.GraceHours != 48 || got.SweepHours != 2 || got.Logout || !got.Enabled {
		t.Fatalf("não aplicou (ou perdeu o que não veio no corpo): %+v", got)
	}
	if !fp.saved || fp.cfg != got {
		t.Fatal("deve gravar no banco")
	}
	select {
	case <-changed:
	default:
		t.Fatal("deve avisar o laço da varredura para reprogramar o ticker")
	}
	rec = doReq(srv.handleGetCleanup, "GET", "/api/settings/cleanup", "")
	if !strings.Contains(rec.Body.String(), `"orphan_grace_hours":48`) {
		t.Fatalf("GET deve devolver o valor efetivo: %s", rec.Body)
	}
}

func TestCleanupPutOutOfRangeIs400(t *testing.T) {
	srv, fp, h := newCleanupServer(t)
	for _, body := range []string{
		`{"orphan_grace_hours":23}`, `{"orphan_grace_hours":2161}`,
		`{"orphan_sweep_hours":0}`, `{"orphan_sweep_hours":49}`, `{bad`,
	} {
		rec := doReq(srv.handlePutCleanup, "PUT", "/api/settings/cleanup", body)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "error") {
			t.Fatalf("%s: esperava 400 com mensagem, veio %d %s", body, rec.Code, rec.Body)
		}
	}
	if fp.saved || h.m.cleanupCfg() != defaultCleanup {
		t.Fatal("valor inválido não pode alterar nada")
	}
	for _, body := range []string{`{"orphan_grace_hours":24}`, `{"orphan_grace_hours":720}`, `{"orphan_grace_hours":2160}`, `{"orphan_sweep_hours":1}`, `{"orphan_sweep_hours":48}`} {
		if rec := doReq(srv.handlePutCleanup, "PUT", "/api/settings/cleanup", body); rec.Code != 200 {
			t.Fatalf("%s é válido: %d", body, rec.Code)
		}
	}
}

func TestCleanupDisabledDoesNothing(t *testing.T) {
	h := newOrphanHarness(t)
	ctx := context.Background()
	h.m.checkInbox(ctx, h.s) // vista
	h.m.cleanup.set(cleanupSettings{Enabled: false, GraceHours: 24, SweepHours: 12, Logout: true})
	h.code.Store(404)
	h.m.checkInbox(ctx, h.s)
	if len(h.logouts) != 0 {
		t.Fatal("limpeza desligada não desvincula")
	}
	if w, _ := h.watch.getInboxWatch(ctx, "orph"); w.orphanSince != 0 {
		t.Fatal("limpeza desligada não marca como órfã")
	}
	// uma marca antiga vencida também não é apagada
	w, _ := h.watch.getInboxWatch(ctx, "orph")
	h.watch.w["orph"] = inboxWatch{key: w.key, seen: true, orphanSince: time.Now().Add(-1000 * time.Hour).UnixMilli()}
	h.m.purgeOrphans(ctx)
	if len(h.deletes) != 0 {
		t.Fatal("limpeza desligada não apaga")
	}
}

func TestCleanupGraceRespected(t *testing.T) {
	h := newOrphanHarness(t)
	ctx := context.Background()
	h.m.cleanup.set(cleanupSettings{Enabled: true, GraceHours: 168, SweepHours: 12, Logout: true})
	w := h.orphanize(t)
	set := func(ago time.Duration) {
		h.watch.w["orph"] = inboxWatch{key: w.key, seen: true, orphanSince: time.Now().Add(-ago).UnixMilli()}
	}
	set(167 * time.Hour)
	h.m.purgeOrphans(ctx)
	if len(h.deletes) != 0 {
		t.Fatal("não apaga antes do prazo configurado (168 h)")
	}
	set(169 * time.Hour)
	h.m.purgeOrphans(ctx)
	if len(h.deletes) != 1 {
		t.Fatal("apaga depois do prazo configurado")
	}
	o := h.origins[0]
	if o.Kind != originOrphanCleanup || !strings.Contains(o.Detail, "inbox=9") || !strings.Contains(o.Detail, "grace_hours=168") || !strings.Contains(o.Detail, "orphan_since=") {
		t.Fatalf("origem da limpeza incompleta: %+v", o)
	}
	// mudar o prazo vale sem reiniciar: com 24 h, 25 h já vence
	h.deletes = nil
	h.m.cleanup.set(cleanupSettings{Enabled: true, GraceHours: 24, SweepHours: 12, Logout: true})
	set(25 * time.Hour)
	h.m.purgeOrphans(ctx)
	if len(h.deletes) != 1 {
		t.Fatal("prazo novo aplicado sem reiniciar")
	}
}

func TestCleanupLogoutOffOnlyMarks(t *testing.T) {
	h := newOrphanHarness(t)
	ctx := context.Background()
	h.m.cleanup.set(cleanupSettings{Enabled: true, GraceHours: 24, SweepHours: 12, Logout: false})
	h.linked.Store(true) // o número segue vinculado
	h.m.checkInbox(ctx, h.s)
	h.code.Store(404)
	h.m.checkInbox(ctx, h.s)
	if len(h.logouts) != 0 {
		t.Fatal("orphan_logout=false não desvincula")
	}
	w, _ := h.watch.getInboxWatch(ctx, "orph")
	if w.orphanSince == 0 {
		t.Fatal("mas marca como órfã")
	}
	// vence o prazo e a inbox segue 404: apaga mesmo vinculada
	h.watch.w["orph"] = inboxWatch{key: w.key, seen: true, orphanSince: time.Now().Add(-25 * time.Hour).UnixMilli()}
	h.m.purgeOrphans(ctx)
	if len(h.deletes) != 1 {
		t.Fatalf("vence o prazo: apaga: %v", h.deletes)
	}
}

func TestCleanupLogoutOffRecoveredWhenInboxBack(t *testing.T) {
	h := newOrphanHarness(t)
	ctx := context.Background()
	h.m.cleanup.set(cleanupSettings{Enabled: true, GraceHours: 24, SweepHours: 12, Logout: false})
	h.linked.Store(true)
	h.m.checkInbox(ctx, h.s)
	h.code.Store(404)
	h.m.checkInbox(ctx, h.s)
	w, _ := h.watch.getInboxWatch(ctx, "orph")
	// a inbox voltou (outra inbox ligada): a sessão nunca saiu do ar, então não se apaga
	h.code.Store(200)
	h.watch.w["orph"] = inboxWatch{key: w.key, seen: true, orphanSince: time.Now().Add(-25 * time.Hour).UnixMilli()}
	h.m.purgeOrphans(ctx)
	if len(h.deletes) != 0 {
		t.Fatal("inbox existe de novo: não apaga")
	}
	if got, _ := h.watch.getInboxWatch(ctx, "orph"); got.orphanSince != 0 {
		t.Fatal("marca limpa")
	}
}

func TestCleanupProtectedSessionNeverTouched(t *testing.T) {
	h := newOrphanHarness(t)
	ctx := context.Background()
	h.m.checkInbox(ctx, h.s) // vista
	h.s.protected.Store(true)
	h.code.Store(404)
	h.m.checkInbox(ctx, h.s)
	if len(h.logouts) != 0 {
		t.Fatal("protegida não é desvinculada")
	}
	if w, _ := h.watch.getInboxWatch(ctx, "orph"); w.orphanSince != 0 {
		t.Fatal("protegida não é marcada")
	}
	// já estava órfã e depois foi protegida: a marca sai e não se apaga
	h.s.protected.Store(false)
	w := h.orphanize(t)
	h.s.protected.Store(true)
	h.watch.w["orph"] = inboxWatch{key: w.key, seen: true, orphanSince: time.Now().Add(-1000 * time.Hour).UnixMilli()}
	h.deletes = nil
	h.m.purgeOrphans(ctx)
	if len(h.deletes) != 0 {
		t.Fatal("protegida nunca é apagada pela limpeza")
	}
	if got, _ := h.watch.getInboxWatch(ctx, "orph"); got.orphanSince != 0 {
		t.Fatal("a marca de órfã da protegida deve ser limpa")
	}
}

func TestCleanupSessionWithoutChatwootNeverEnters(t *testing.T) {
	h := newOrphanHarness(t)
	ctx := context.Background()
	orig := h.s.getChatwoot()
	h.s.setChatwoot(ChatwootConfig{})
	h.code.Store(404)
	for i := 0; i < 3; i++ {
		h.m.checkInbox(ctx, h.s)
	}
	if len(h.logouts) != 0 || len(h.watch.w) != 0 {
		t.Fatalf("sem Chatwoot nunca entra na limpeza: %v %v", h.logouts, h.watch.w)
	}
	// estava órfã e alguém tirou a integração: a marca sai e não se apaga
	h.s.setChatwoot(orig)
	w := h.orphanize(t)
	h.s.setChatwoot(ChatwootConfig{})
	h.watch.w["orph"] = inboxWatch{key: w.key, seen: true, orphanSince: time.Now().Add(-1000 * time.Hour).UnixMilli()}
	h.deletes = nil
	h.m.purgeOrphans(ctx)
	if len(h.deletes) != 0 {
		t.Fatal("sessão que perdeu o Chatwoot não é apagada")
	}
	if got, _ := h.watch.getInboxWatch(ctx, "orph"); got.orphanSince != 0 {
		t.Fatal("marca limpa")
	}
}

func TestSetProtectedEndpoint(t *testing.T) {
	srv, fp, h := newCleanupServer(t)
	ctx := context.Background()
	h.orphanize(t)
	if rec := doReq(srv.handleSetProtected, "PUT", "/x", `{}`); rec.Code != 400 {
		t.Fatalf("sem o campo: 400, veio %d", rec.Code)
	}
	rec := doReq(srv.handleSetProtected, "PUT", "/x", `{"protected":true}`)
	if rec.Code != 200 || !h.s.protected.Load() || !fp.protected["orph"] {
		t.Fatalf("deve proteger: %d %s", rec.Code, rec.Body)
	}
	if got, _ := h.watch.getInboxWatch(ctx, "orph"); got.orphanSince != 0 {
		t.Fatal("proteger limpa a marca de órfã")
	}
	doReq(srv.handleSetProtected, "PUT", "/x", `{"protected":false}`)
	if h.s.protected.Load() || fp.protected["orph"] {
		t.Fatal("deve desproteger")
	}
}

func TestDeletionLogAndOrigin(t *testing.T) {
	srv, fp, h := newCleanupServer(t)
	h.m.recordDeletion(context.Background(), deletionRecord{SessionID: "a", Name: "Ventas", JID: "5199@s.whatsapp.net", Origin: originOrphanCleanup, Detail: "inbox=9"})
	req := httptest.NewRequest("DELETE", "/api/sessions/b", nil)
	req.Header.Set("X-API-Key", "secreto-mestra")
	req.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	req.Header.Set("User-Agent", "curl/8")
	t.Setenv("WACALLS_API_KEY", "secreto-mestra")
	o := deleteOriginFromRequest(req)
	if o.Kind != originAPI || !strings.Contains(o.Detail, "key=master_key") || !strings.Contains(o.Detail, "ip=203.0.113.7") || !strings.Contains(o.Detail, "curl/8") {
		t.Fatalf("origem da API: %+v", o)
	}
	if strings.Contains(o.Detail, "secreto-mestra") {
		t.Fatal("nunca grava a chave")
	}
	h.m.recordDeletion(context.Background(), deletionRecord{SessionID: "b", Name: "Soporte", Origin: o.Kind, Detail: o.Detail})
	if len(fp.deletions) != 2 {
		t.Fatalf("cada apagamento deixa uma linha: %d", len(fp.deletions))
	}
	rec := doReq(srv.handleListDeletions, "GET", "/api/settings/deletions?limit=1", "")
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte(`"origin":"api"`)) || bytes.Contains(rec.Body.Bytes(), []byte("orphan_cleanup")) {
		t.Fatalf("lista (mais recente primeiro, com limit): %d %s", rec.Code, rec.Body)
	}
	if rec := doReq(srv.handleListDeletions, "GET", "/x?limit=abc", ""); rec.Code != 400 {
		t.Fatal("limit inválido: 400")
	}
}

func TestDeleteOriginKinds(t *testing.T) {
	t.Setenv("WACALLS_API_KEY", "m")
	t.Setenv("WACALLS_WIDGET_KEY", "w")
	mk := func(key, client string) string {
		r := httptest.NewRequest("DELETE", "/api/sessions/x", nil)
		r.Header.Set("X-API-Key", key)
		if client != "" {
			r.Header.Set("X-Client-Id", client)
		}
		return deleteOriginFromRequest(r).Detail
	}
	if !strings.Contains(mk("m", ""), "key=master_key") || !strings.Contains(mk("w", ""), "key=widget_key") ||
		!strings.Contains(mk("m", "mcp"), "key=mcp") || !strings.Contains(mk("zzz", ""), "key=unknown") {
		t.Fatal("tipos de chave mal classificados")
	}
	t.Setenv("WACALLS_API_KEY", "")
	if !strings.Contains(mk("", ""), "key=no_auth") {
		t.Fatal("sem autenticação configurada")
	}
}

// o ticker se reprograma: set() avisa e o canal tem capacidade 1 (nunca bloqueia).
func TestCleanupHolderNotifyNeverBlocks(t *testing.T) {
	var h cleanupHolder
	for i := 0; i < 5; i++ {
		h.set(defaultCleanup)
	}
	<-h.notify()
	select {
	case <-h.notify():
		t.Fatal("só um aviso pendente")
	default:
	}
}
