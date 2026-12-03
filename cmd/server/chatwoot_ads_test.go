package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdAttributes(t *testing.T) {
	got := adAttributes(map[string]any{
		"ctwaClid": "CLID1", "sourceId": "120247", "title": " Mezcladora ", "utmSource": "FB_Ads",
		"sourceUrl": "https://fb.me/x", "body": "descripción",
	})
	want := map[string]string{"ctwa_clid": "CLID1", "meta_ad_id": "120247", "anuncio_titulo": "Mezcladora", "anuncio_origen": "FB_Ads", "anuncio_enlace": "https://fb.me/x", "anuncio_descripcion": "descripción"}
	if len(got) != len(want) {
		t.Fatalf("atributos = %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %s", k, got[k], v)
		}
	}
	if src := adAttributes(map[string]any{"ctwaClid": "c", "sourceApp": "instagram"})["anuncio_origen"]; src != "instagram" {
		t.Errorf("sem utmSource usa o app de origem: %v", src)
	}
	if got := adAttributes(map[string]any{"title": "Página", "entryPointSource": "click_to_chat_link"}); len(got) != 0 {
		t.Errorf("link wa.me não é anúncio, não vira atributo: %v", got)
	}
}

func TestMergeConversationAttrsKeepsOthers(t *testing.T) {
	var posted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/accounts/1/conversations/55":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 55, "custom_attributes": map[string]any{"ciudad": "LIMA", "meta_ad_id": "viejo"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/accounts/1/conversations/55/custom_attributes":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			posted = asMap(b["custom_attributes"])
			_ = json.NewEncoder(w).Encode(map[string]any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cfg := ChatwootConfig{URL: srv.URL, AccountID: 1, AccountToken: "t", InboxID: 2}
	if err := cfg.mergeConversationAttrs(55, map[string]any{"meta_ad_id": "nuevo", "ctwa_clid": "C"}); err != nil {
		t.Fatal(err)
	}
	if posted["ciudad"] != "LIMA" || posted["meta_ad_id"] != "nuevo" || posted["ctwa_clid"] != "C" {
		t.Fatalf("deve somar aos atributos existentes (o anúncio mais recente vence): %v", posted)
	}
}

func TestAccountAdAttributesOnlyDefinedKeys(t *testing.T) {
	defs := []map[string]any{{"attribute_key": "ciudad"}, {"attribute_key": "meta_ad_id"}}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(defs)
	}))
	defer srv.Close()
	ref := map[string]any{"ctwaClid": "C", "sourceId": "1", "title": "Mezcladora", "sourceUrl": "https://fb.me/x"}
	off := ChatwootConfig{URL: srv.URL, AccountID: 8, AccountToken: "t", InboxID: 1}
	if got := off.accountAdAttributes(ref); len(got) != 0 {
		t.Fatalf("sem ctwa_clid definido na conta: não grava nada, veio %v", got)
	}
	defs = append(defs, map[string]any{"attribute_key": "ctwa_clid"}, map[string]any{"attribute_key": "anuncio_titulo"})
	on := ChatwootConfig{URL: srv.URL, AccountID: 9, AccountToken: "t", InboxID: 2}
	got := on.accountAdAttributes(ref)
	if len(got) != 3 || got["ctwa_clid"] != "C" || got["meta_ad_id"] != "1" || got["anuncio_titulo"] != "Mezcladora" {
		t.Fatalf("só os atributos que a conta tem: %v", got)
	}
	_ = on.accountAdAttributes(ref)
	if calls != 2 {
		t.Fatalf("as definições ficam em cache por conta: %d chamadas", calls)
	}
}

func TestAdAttributes_Descripcion(t *testing.T) {
	desc := func(body string) any {
		return adAttributes(map[string]any{"ctwaClid": "C", "body": body})["anuncio_descripcion"]
	}
	if got := desc("Mezcladora de 9 pies"); got != "Mezcladora de 9 pies" {
		t.Errorf("corta: %v", got)
	}
	// indentação por linha fora (vira bloco de código no markdown do Chatwoot)
	if got := desc("Intro\n\n    ⚙️ Motor\n\t🏔️ Turbo\n"); got != "Intro\n\n⚙️ Motor\n🏔️ Turbo" {
		t.Errorf("indentada: %q", got)
	}
	// larga: no máximo 1500 runes, com "…" no final
	long := strings.Repeat("ñ", 4000)
	got, _ := desc(long).(string)
	if r := []rune(got); len(r) != adDescriptionMax || r[len(r)-1] != '…' {
		t.Errorf("larga: %d runes, termina em %q", len(r), string(r[len(r)-1]))
	}
	// no limite exato não corta
	exact := strings.Repeat("a", adDescriptionMax)
	if got := desc(exact); got != exact {
		t.Error("com exatamente 1500 runes não deve cortar")
	}
	if got := desc("   "); got != nil {
		t.Errorf("descrição vazia não vira atributo: %v", got)
	}
	if got := adAttributes(map[string]any{"body": "x", "entryPointSource": "click_to_chat_link"}); len(got) != 0 {
		t.Errorf("fora de anúncio não grava: %v", got)
	}
}

func TestAccountAdAttributes_DescripcionOnlyIfDefined(t *testing.T) {
	ref := map[string]any{"ctwaClid": "C", "body": "Texto del anuncio"}
	mk := func(account int, keys ...string) ChatwootConfig {
		defs := []map[string]any{}
		for _, k := range keys {
			defs = append(defs, map[string]any{"attribute_key": k})
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(defs)
		}))
		t.Cleanup(srv.Close)
		return ChatwootConfig{URL: srv.URL, AccountID: account, AccountToken: "t", InboxID: 1}
	}
	if got := mk(701, "ctwa_clid").accountAdAttributes(ref); got["anuncio_descripcion"] != nil {
		t.Errorf("sem a chave definida na conta não se grava: %v", got)
	}
	if got := mk(702, "ctwa_clid", "anuncio_descripcion").accountAdAttributes(ref); got["anuncio_descripcion"] != "Texto del anuncio" {
		t.Errorf("com a chave definida se grava: %v", got)
	}
	// sem ctwa_clid definido a opção da conta está desligada, mesmo com a chave
	if got := mk(703, "anuncio_descripcion").accountAdAttributes(ref); len(got) != 0 {
		t.Errorf("sem ctwa_clid: nada: %v", got)
	}
}
