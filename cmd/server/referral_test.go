package main

import (
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// adMessage monta uma extendedTextMessage com ExternalAdReplyInfo, como chega a
// primeira resposta a um anúncio Click to WhatsApp.
func adMessage() *waE2E.Message {
	return &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("Oi, vi o anúncio"),
			ContextInfo: &waE2E.ContextInfo{
				ExternalAdReply: &waE2E.ContextInfo_ExternalAdReplyInfo{
					Title:      proto.String("Promoção de inverno"),
					Body:       proto.String("50% off"),
					SourceType: proto.String("ad"),
					SourceID:   proto.String("120210000000000000"),
					SourceURL:  proto.String("https://fb.me/abc"),
					CtwaClid:   proto.String("ARzYABCDEF123"),
					Ref:        proto.String("campanha_x"),
				},
			},
		},
	}
}

func TestMessageReferral_Ad(t *testing.T) {
	ref := messageReferral(adMessage())
	if ref == nil {
		t.Fatal("esperava referral de anúncio")
	}
	if ref["ctwaClid"] != "ARzYABCDEF123" {
		t.Errorf("ctwaClid = %v", ref["ctwaClid"])
	}
	if ref["sourceUrl"] != "https://fb.me/abc" {
		t.Errorf("sourceUrl = %v", ref["sourceUrl"])
	}
	if ref["ref"] != "campanha_x" {
		t.Errorf("ref = %v", ref["ref"])
	}
}

func TestMessageReferral_None(t *testing.T) {
	plain := &waE2E.Message{Conversation: proto.String("mensagem normal")}
	if ref := messageReferral(plain); ref != nil {
		t.Errorf("mensagem sem anúncio não deveria ter referral, veio %v", ref)
	}
}

func TestFormatReferralNote(t *testing.T) {
	note := formatReferralNote(messageReferral(adMessage()))
	if !strings.Contains(note, "Click to WhatsApp") {
		t.Errorf("nota sem cabeçalho: %q", note)
	}
	if !strings.Contains(note, "ARzYABCDEF123") {
		t.Errorf("nota sem ctwa_clid: %q", note)
	}
	indented := formatReferralNote(map[string]any{"ctwaClid": "x", "body": "Intro\n\n    ⚙️ Motor\n\t🏔️ Turbo"})
	if strings.Contains(indented, "\n    ") || strings.Contains(indented, "\n\t") {
		t.Errorf("descrição com indentação vira bloco de código no Chatwoot: %q", indented)
	}
	line := referralLine(map[string]any{"ctwaClid": "x", "title": "Mezcladora", "body": "\n  ¿Tu obra necesita mezclas parejas y a tiempo? 🏗️\n\nConoce la Mezcladora..."})
	if line != "📢 _Desde el anuncio: Mezcladora — ¿Tu obra necesita mezclas parejas y a tiempo? 🏗️_\n" {
		t.Errorf("linha do anúncio = %q", line)
	}
	if referralLine(nil) != "" || referralLine(map[string]any{"ctwaClid": "x"}) != "📢 _Desde un anuncio_\n" {
		t.Error("sem anúncio: vazio; sem título/descrição: genérico")
	}
	if referralLine(map[string]any{"title": "Página", "entryPointSource": "click_to_chat_link"}) != "" {
		t.Error("link wa.me não é anúncio: sem linha de anúncio")
	}
	if formatReferralNote(nil) != "" {
		t.Error("referral nil deveria dar nota vazia")
	}
}

// #202: link wa.me/busca trazem entryPointSource sem anúncio — não pode virar
// "Contato veio de um anúncio".
func TestFormatReferralNote_NotAd(t *testing.T) {
	cases := map[string]string{
		"click_to_chat_link":     "Origen: enlace de WhatsApp",
		"phone_number_hyperlink": "Origen: enlace de número de teléfono",
		"contact_search":         "Origen: búsqueda de contacto",
		"global_search_new_chat": "Origen: búsqueda de WhatsApp",
		"algo_novo":              "Origen no identificado* (algo_novo)",
	}
	for src, want := range cases {
		m := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String("oi"),
			ContextInfo: &waE2E.ContextInfo{EntryPointConversionSource: proto.String(src)},
		}}
		note := formatReferralNote(messageReferral(m))
		if strings.Contains(note, "anúncio") || strings.Contains(note, "anuncio") {
			t.Errorf("%s: rotulado como anúncio: %q", src, note)
		}
		if !strings.Contains(note, want) {
			t.Errorf("%s: esperava %q em %q", src, want, note)
		}
	}
}

// ExternalAdReply sem ctwa_clid nem sourceType "ad" (ex.: prévia de link de
// outro app) e sem origem: nenhuma nota.
func TestFormatReferralNote_ExternalReplyWithoutAd(t *testing.T) {
	m := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("veja"),
		ContextInfo: &waE2E.ContextInfo{ExternalAdReply: &waE2E.ContextInfo_ExternalAdReplyInfo{
			Title:     proto.String("Página"),
			SourceURL: proto.String("https://exemplo.com"),
			SourceID:  proto.String("123"),
		}},
	}}
	if note := formatReferralNote(messageReferral(m)); note != "" {
		t.Errorf("não deveria gerar nota: %q", note)
	}
}

// anúncio reconhecido só pelo sourceType (sem ctwa_clid) continua anúncio.
func TestFormatReferralNote_AdBySourceType(t *testing.T) {
	ref := map[string]any{"sourceType": "ad", "title": "Promo", "entryPointSource": "ctwa_ad"}
	if note := formatReferralNote(ref); !strings.Contains(note, "Click to WhatsApp") {
		t.Errorf("sourceType=ad deveria ser anúncio: %q", note)
	}
}

func TestReferralDedup(t *testing.T) {
	r := &referralSeen{m: map[string]referralEntry{}}
	now := time.Now()
	adA := map[string]any{"ctwaClid": "AAA", "sourceId": "1"}
	adB := map[string]any{"ctwaClid": "BBB", "sourceId": "2"}
	kA := referralKey("s1", "chat1", adA)
	kB := referralKey("s1", "chat1", adB)
	if kA == kB || kA == referralKey("s1", "chat2", adA) || kA == referralKey("s2", "chat1", adA) {
		t.Fatal("claves deberían diferir por clid, chat y sesión")
	}
	if !r.claim(kA, "m1", now) {
		t.Fatal("primera mensaje debe postear")
	}
	if r.claim(kA, "m2", now) {
		t.Fatal("mismo clid en otra mensaje no debe repetir")
	}
	if !r.claim(kA, "m1", now) {
		t.Fatal("reentrega de la primera mensaje debe seguir siendo la primera")
	}
	if !r.claim(kB, "m3", now) {
		t.Fatal("otro anuncio debe generar nota nueva")
	}
	if !r.claim(kA, "m4", now.Add(referralTTL+time.Hour)) {
		t.Fatal("tras el TTL puede volver a postear")
	}
	r.release(kB, "m3")
	if !r.claim(kB, "m5", now) {
		t.Fatal("tras release otra mensaje puede postear")
	}
	// sin clid: entryPointSource + sourceId
	k1 := referralKey("s", "c", map[string]any{"entryPointSource": "click_to_chat_link"})
	k2 := referralKey("s", "c", map[string]any{"entryPointSource": "contact_search"})
	if k1 == "" || k1 == k2 {
		t.Fatal("clave sin clid incorrecta")
	}
	if referralKey("s", "c", map[string]any{}) != "" {
		t.Fatal("sin origen la clave es vacía")
	}
}
