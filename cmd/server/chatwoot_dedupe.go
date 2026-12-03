package main

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Idempotência da entrega WhatsApp -> Chatwoot.
//
// O Chatwoot NÃO deduplica por source_id (índice não único, sem validação): se o
// mesmo job rodar duas vezes — o handler recebe a mesma mensagem repetida (visto
// em chats @lid de anúncio) ou a fila reentrega algo que já chegou —, a mensagem,
// a nota do anúncio e a imagem saem duplicadas. Quem garante "uma vez só" é o
// CallFull: candado em memória enquanto o job corre + consulta a chatwoot_msg_refs
// (gravada logo após o Chatwoot criar a mensagem) + marca em memória com TTL para
// o que não deixa referência (notas privadas, tipos sem ID).

const cwPublishedTTL = 24 * time.Hour

var (
	cwInflight        sync.Map // "<sessão>|<sourceID>" -> struct{}: job em execução
	cwPublished       sync.Map // "<sessão>|<sourceID>" -> time.Time: já publicado com sucesso
	cwPublishedInsert atomic.Int64
)

// cwRefLookup consulta chatwoot_msg_refs; variável para os testes trocarem.
var cwRefLookup = func(s *Session, waID string) (convID, msgID int, found bool, err error) {
	st := s.store()
	if st == nil {
		return 0, 0, false, nil
	}
	ctx, cancel := context.WithTimeout(s.mgr.appCtx, 5*time.Second)
	defer cancel()
	convID, msgID, _, found, err = st.findCWRef(ctx, s.id, waID)
	return
}

// dedupableSourceID: só os source_id reais de mensagem do WhatsApp. Os derivados
// (":edit:", ":ref", ":del"...) já são únicos por construção.
func dedupableSourceID(id string) bool {
	return id != "" && !strings.Contains(id, ":")
}

// nothingToPost: job sem texto, mídia nem origem de anúncio (protocolo etc.).
func (j cwJob) nothingToPost() bool {
	return strings.TrimSpace(j.Text) == "" && !j.hasMedia() && formatReferralNote(j.Referral) == ""
}

// beginPublish decide se o job pode rodar. proceed=false: descartar (já
// publicado ou outro igual em execução). Com proceed=true, done(ok) deve ser
// chamado ao terminar; ok=true grava a marca de "já publicado".
func (s *Session) beginPublish(j cwJob) (done func(ok bool), proceed bool) {
	if !dedupableSourceID(j.SourceID) || j.nothingToPost() {
		return func(bool) {}, true
	}
	key := s.id + "|" + j.SourceID
	lg := s.adLogger()
	if _, loaded := cwInflight.LoadOrStore(key, struct{}{}); loaded {
		lg.Debug("chatwoot: mensagem já em entrega, se descarta a repetida", "source", j.SourceID)
		return nil, false
	}
	release := func() { cwInflight.Delete(key) }
	if v, ok := cwPublished.Load(key); ok && time.Since(v.(time.Time)) <= cwPublishedTTL {
		release()
		lg.Info("chatwoot: mensaje ya publicado, se omite", "source", j.SourceID, "cw_msg_id", 0, "via", "memoria")
		return nil, false
	}
	conv, msg, found, err := cwRefLookup(s, j.SourceID)
	if err != nil {
		// erro de BD: segue como antes (melhor duplicar que perder a mensagem)
		lg.Warn("chatwoot: consultar mensagem já publicada falhou; segue a entrega", "err", err, "source", j.SourceID)
	} else if found {
		release()
		lg.Info("chatwoot: mensaje ya publicado, se omite", "source", j.SourceID, "cw_msg_id", msg, "conv", conv)
		return nil, false
	}
	return func(ok bool) {
		if ok {
			cwPublished.Store(key, time.Now())
			if cwPublishedInsert.Add(1)%200 == 0 {
				prunePublished(time.Now())
			}
		}
		release()
	}, true
}

func prunePublished(now time.Time) {
	cwPublished.Range(func(k, v any) bool {
		if now.Sub(v.(time.Time)) > cwPublishedTTL {
			cwPublished.Delete(k)
		}
		return true
	})
}

// set_message_source_id é um endpoint do CRM original; no ChatFull não existe e
// responde 404. Depois de um 404 não se volta a chamar para a conta durante 1 h.
const cwSourceIDBackoff = time.Hour

var cwSourceIDMissing sync.Map // "<url>|<conta>" -> time.Time

func (c ChatwootConfig) sourceIDKey() string { return c.URL + "|" + itoa(c.AccountID) }

func (c ChatwootConfig) sourceIDEndpointMissing() bool {
	v, ok := cwSourceIDMissing.Load(c.sourceIDKey())
	return ok && time.Since(v.(time.Time)) < cwSourceIDBackoff
}
