package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cwFake: Chatwoot de mentira que conta as publicações (mensagens POST).
type cwFake struct {
	*httptest.Server
	posts atomic.Int32
	delay time.Duration
}

func newCWFake(t *testing.T, delay time.Duration) (*cwFake, ChatwootConfig) {
	f := &cwFake{delay: delay}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/contacts/search"):
			_, _ = w.Write([]byte(`{"payload":[{"id":7,"identifier":"5511999@s.whatsapp.net","contact_inboxes":[{"inbox_id":1,"source_id":"src"}]}]}`))
		case strings.HasSuffix(p, "/conversations") && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"payload":[]}`))
		case strings.HasSuffix(p, "/conversations"):
			_, _ = w.Write([]byte(`{"id":9}`))
		case strings.HasSuffix(p, "/messages") && r.Method == http.MethodPost:
			f.posts.Add(1)
			time.Sleep(f.delay)
			_, _ = w.Write([]byte(`{"id":100}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(f.Close)
	return f, ChatwootConfig{URL: f.URL, AccountID: 1, AccountToken: "x", InboxID: 1}
}

func dedupeJob(id string) cwJob {
	return cwJob{ChatID: "5511999@s.whatsapp.net", Phone: "5511999", Name: "N", SourceID: id, Text: "hola"}
}

func resetDedupe(t *testing.T, found bool, err error) *atomic.Int32 {
	cwInflight.Range(func(k, _ any) bool { cwInflight.Delete(k); return true })
	cwPublished.Range(func(k, _ any) bool { cwPublished.Delete(k); return true })
	var lookups atomic.Int32
	old := cwRefLookup
	cwRefLookup = func(*Session, string) (int, int, bool, error) {
		lookups.Add(1)
		if found {
			return 9, 100, true, nil
		}
		return 0, 0, false, err
	}
	t.Cleanup(func() { cwRefLookup = old })
	return &lookups
}

func TestDedupe_SameJobTwiceOnePost(t *testing.T) {
	resetDedupe(t, false, nil)
	f, cfg := newCWFake(t, 0)
	s := &Session{id: "s1"}
	j := dedupeJob("WAID1")
	for i := 0; i < 2; i++ {
		if err := s.execChatwootJob(cfg, j); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.posts.Load(); n != 1 {
		t.Fatalf("publicações = %d, queria 1", n)
	}
}

func TestDedupe_ConcurrentJobsOnePost(t *testing.T) {
	resetDedupe(t, false, nil)
	f, cfg := newCWFake(t, 150*time.Millisecond)
	s := &Session{id: "s1"}
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = s.execChatwootJob(cfg, dedupeJob("WAID2")) }()
	}
	wg.Wait()
	if n := f.posts.Load(); n != 1 {
		t.Fatalf("publicações = %d, queria 1", n)
	}
}

func TestDedupe_AlreadyInRefsSkipsEverything(t *testing.T) {
	lookups := resetDedupe(t, true, nil)
	f, cfg := newCWFake(t, 0)
	var logs bytes.Buffer
	s := &Session{id: "s1", log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	j := dedupeJob("WAID3")
	j.Referral = map[string]any{"ctwaClid": "c1", "sourceType": "ad", "title": "T"}
	if err := s.execChatwootJob(cfg, j); err != nil {
		t.Fatal(err)
	}
	if f.posts.Load() != 0 || lookups.Load() != 1 {
		t.Fatalf("posts=%d lookups=%d: com ref existente não se publica nada (nem nota)", f.posts.Load(), lookups.Load())
	}
	if !strings.Contains(logs.String(), "mensaje ya publicado, se omite") || !strings.Contains(logs.String(), "cw_msg_id=100") {
		t.Fatalf("falta o log Info: %s", logs.String())
	}
}

func TestDedupe_DerivedSourceIDsStillPost(t *testing.T) {
	lookups := resetDedupe(t, true, nil) // mesmo "achando" ref, não deve consultar
	f, cfg := newCWFake(t, 0)
	s := &Session{id: "s1"}
	for _, id := range []string{"WAID4:edit:1700000000", "WAID4:ref", "WAID4:del"} {
		if err := s.execChatwootJob(cfg, dedupeJob(id)); err != nil {
			t.Fatal(err)
		}
	}
	if f.posts.Load() != 3 || lookups.Load() != 0 {
		t.Fatalf("posts=%d lookups=%d, queria 3 e 0", f.posts.Load(), lookups.Load())
	}
}

func TestDedupe_DBErrorStillPublishes(t *testing.T) {
	resetDedupe(t, false, errors.New("db caiu"))
	f, cfg := newCWFake(t, 0)
	s := &Session{id: "s1"}
	if err := s.execChatwootJob(cfg, dedupeJob("WAID5")); err != nil {
		t.Fatal(err)
	}
	if f.posts.Load() != 1 {
		t.Fatalf("com erro de BD deve publicar; posts=%d", f.posts.Load())
	}
}

func TestDedupe_FailedJobCanBeRetried(t *testing.T) {
	resetDedupe(t, false, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	cfg := ChatwootConfig{URL: srv.URL, AccountID: 1, AccountToken: "x", InboxID: 1}
	s := &Session{id: "s1"}
	j := dedupeJob("WAID6")
	if err := s.execChatwootJob(cfg, j); err == nil {
		t.Fatal("esperava erro")
	}
	if _, busy := cwInflight.Load("s1|WAID6"); busy {
		t.Fatal("candado não liberado após falha")
	}
	if _, done := cwPublished.Load("s1|WAID6"); done {
		t.Fatal("falha não pode marcar como publicado")
	}
}

func TestDedupe_OutboxRedeliveryAfterPublish(t *testing.T) {
	// a 1ª entrega chegou ao Chatwoot (ref gravada) mas o job falhou depois e foi
	// pra fila: a reentrega acha a ref e não publica.
	resetDedupe(t, true, nil)
	f, cfg := newCWFake(t, 0)
	s := &Session{id: "s1"}
	if err := s.execChatwootJob(cfg, dedupeJob("WAID7")); err != nil {
		t.Fatal(err)
	}
	if f.posts.Load() != 0 {
		t.Fatalf("reentrega duplicou: posts=%d", f.posts.Load())
	}
}

func TestSetMessageSourceID_404LogsDebugAndBacksOff(t *testing.T) {
	cwSourceIDMissing.Range(func(k, _ any) bool { cwSourceIDMissing.Delete(k); return true })
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	var logs bytes.Buffer
	s := &Session{id: "s1", log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		chatwoot: ChatwootConfig{URL: srv.URL, AccountID: 1, AccountToken: "x", InboxID: 1}}
	s.setMessageSourceID(5, "A")
	s.setMessageSourceID(6, "B")
	if calls.Load() != 1 {
		t.Fatalf("chamadas = %d, queria 1 (backoff de 1 h)", calls.Load())
	}
	out := logs.String()
	if !strings.Contains(out, "level=DEBUG") || strings.Contains(out, "level=WARN") {
		t.Fatalf("404 deve ser Debug e não Warn: %s", out)
	}
	// vencido o backoff, volta a chamar
	cwSourceIDMissing.Store(s.chatwoot.sourceIDKey(), time.Now().Add(-2*time.Hour))
	s.setMessageSourceID(7, "C")
	if calls.Load() != 2 {
		t.Fatalf("depois de 1 h devia chamar de novo: %d", calls.Load())
	}
}
