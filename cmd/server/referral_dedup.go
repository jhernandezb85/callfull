package main

import (
	"strings"
	"sync"
	"time"
)

// referralTTL: por quanto tempo lembramos que já avisamos de um anúncio num chat.
const referralTTL = 7 * 24 * time.Hour

// referralSeen lembra, por (sessão, chat, origem), qual mensagem foi a primeira a
// trazer aquele anúncio, para postar a nota privada e a linha "Desde el anuncio"
// só uma vez. É em memória: após reiniciar o servidor a nota pode repetir uma
// vez (aceito). Guarda o ID da mensagem "dona" para que a reentrega do próprio
// job (fila) continue sendo tratada como a primeira, sem duplicar nem perder.
type referralSeen struct {
	mu sync.Mutex
	m  map[string]referralEntry
}

type referralEntry struct {
	owner string
	at    time.Time
}

var adSeen = &referralSeen{m: map[string]referralEntry{}}

// referralKey identifica a origem: ctwa_clid se houver; senão entryPointSource+sourceId.
// Vazio quando não há nada que identifique a origem.
func referralKey(sessionID, chatID string, ref map[string]any) string {
	if clid := strings.TrimSpace(asStr(ref["ctwaClid"])); clid != "" {
		return sessionID + "|" + chatID + "|clid:" + clid
	}
	src := strings.TrimSpace(asStr(ref["entryPointSource"]))
	sid := strings.TrimSpace(asStr(ref["sourceId"]))
	if src == "" && sid == "" {
		return ""
	}
	return sessionID + "|" + chatID + "|src:" + src + "|" + sid
}

// claim devolve true se esta mensagem é a primeira (ou a reentrega da primeira)
// a trazer essa origem. key vazia => true (sem como deduplicar, mantém o comportamento).
func (r *referralSeen) claim(key, msgID string, now time.Time) bool {
	if key == "" {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.m) > 512 { // limpeza barata de vencidos
		for k, e := range r.m {
			if now.Sub(e.at) > referralTTL {
				delete(r.m, k)
			}
		}
	}
	if e, ok := r.m[key]; ok && now.Sub(e.at) <= referralTTL {
		return e.owner == msgID
	}
	r.m[key] = referralEntry{owner: msgID, at: now}
	return true
}

// release desfaz a reivindicação (se a nota não chegou a ser postada, a próxima
// mensagem pode tentar de novo).
func (r *referralSeen) release(key, msgID string) {
	if key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.m[key]; ok && e.owner == msgID {
		delete(r.m, key)
	}
}
