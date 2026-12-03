package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// jpegBytes: cabeçalho JPEG mínimo — o que http.DetectContentType reconhece.
var jpegBytes = append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}, bytes.Repeat([]byte{1}, 64)...)

var pngBytes = append([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, bytes.Repeat([]byte{2}, 64)...)

func TestAdImageHostAllowed(t *testing.T) {
	for _, h := range []string{"scontent.xx.fbcdn.net", "fbcdn.net", "www.facebook.com", "scontent.cdninstagram.com", "mmg.whatsapp.net", "SCONTENT.FBCDN.NET"} {
		if !adImageHostAllowed(h) {
			t.Errorf("%q deveria ser aceito", h)
		}
	}
	for _, h := range []string{"evilfbcdn.net", "fbcdn.net.evil.com", "facebook.com.evil.com", "example.com", "127.0.0.1", "localhost", "", "notwhatsapp.net"} {
		if adImageHostAllowed(h) {
			t.Errorf("%q NÃO deveria ser aceito", h)
		}
	}
}

// adCDN: servidor https que faz de CDN; hits conta as chamadas por caminho.
type adCDN struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func (c *adCDN) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[path]
}

func newAdCDN(t *testing.T) *adCDN {
	c := &adCDN{hits: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.hits[r.URL.Path]++
		c.mu.Unlock()
		switch r.URL.Path {
		case "/thumb.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpegBytes)
		case "/media.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/video.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("....ftypmp42"))
		case "/page.html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html></html>"))
		case "/fake.jpg": // diz image/jpeg mas não é imagem
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("<html>no soy imagen</html>"))
		case "/vector.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte("<svg xmlns='http://www.w3.org/2000/svg'/>"))
		case "/big-length.jpg": // declara o tamanho
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", "6291456")
			_, _ = w.Write(jpegBytes)
		case "/big-stream.jpg": // sem Content-Length: 6 MB reais
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpegBytes)
			_, _ = w.Write(bytes.Repeat([]byte{3}, 6<<20))
		case "/redir-ok":
			http.Redirect(w, r, "/thumb.jpg", http.StatusFound)
		case "/redir-evil":
			u, _ := url.Parse(c.URL)
			http.Redirect(w, r, "https://localhost:"+u.Port()+"/thumb.jpg", http.StatusFound)
		case "/redir-http":
			http.Redirect(w, r, "http://127.0.0.1/thumb.jpg", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	})
	c.Server = httptest.NewTLSServer(mux)
	t.Cleanup(c.Close)
	return c
}

// fetcher de teste: confia no certificado do servidor local e só aceita 127.0.0.1.
func (c *adCDN) fetcher() *adImageFetcher {
	return newAdImageFetcher(c.Client(), func(h string) bool { return h == "127.0.0.1" })
}

func TestAdImageFetch_Restrictions(t *testing.T) {
	cdn := newAdCDN(t)
	f := cdn.fetcher()

	if img, err := f.fetch(cdn.URL + "/thumb.jpg"); err != nil || img.Ext != ".jpg" || img.Mime != "image/jpeg" {
		t.Fatalf("imagem boa: %v %v", img, err)
	}
	if img, err := f.fetch(cdn.URL + "/media.png"); err != nil || img.Ext != ".png" {
		t.Fatalf("png: %v %v", img, err)
	}
	if img, err := f.fetch(cdn.URL + "/redir-ok"); err != nil || img == nil {
		t.Fatalf("redirecionamento dentro do mesmo host deve valer: %v", err)
	}

	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpegBytes)
	}))
	defer plain.Close()
	bad := map[string]string{
		"http (sem TLS)":             plain.URL + "/thumb.jpg",
		"host fora da lista":         "https://example.com/thumb.jpg",
		"credenciais na URL":         "https://user:pw@127.0.0.1/x.jpg",
		"esquema file":               "file:///etc/passwd",
		"redireção a outro host":     cdn.URL + "/redir-evil",
		"redireção a http":           cdn.URL + "/redir-http",
		"mais de 5 MB (declarado)":   cdn.URL + "/big-length.jpg",
		"mais de 5 MB (sem tamanho)": cdn.URL + "/big-stream.jpg",
		"content-type não imagem":    cdn.URL + "/page.html",
		"vídeo":                      cdn.URL + "/video.mp4",
		"cabeçalho mente":            cdn.URL + "/fake.jpg",
		"svg":                        cdn.URL + "/vector.svg",
		"404":                        cdn.URL + "/nada.jpg",
	}
	for name, u := range bad {
		if img, err := f.fetch(u); err == nil {
			t.Errorf("%s: deveria ser rejeitado, veio %v", name, img)
		}
	}
	// o fetcher de produção (lista da Meta) rejeita sem sair à internet
	for _, u := range []string{"https://example.com/a.jpg", "http://scontent.xx.fbcdn.net/a.jpg", "https://evilfbcdn.net/a.jpg"} {
		if _, err := adFetcher.fetch(u); err == nil {
			t.Errorf("produção aceitou %s", u)
		}
	}
	// a mensagem de erro não carrega a URL (vai para o log)
	if _, err := f.fetch(cdn.URL + "/nada.jpg"); err != nil && strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("erro com URL: %v", err)
	}
}

func TestAdImagePick_Order(t *testing.T) {
	cdn := newAdCDN(t)
	f := cdn.fetcher()
	emb := base64.StdEncoding.EncodeToString(pngBytes)

	// 1) thumbnailUrl primeiro
	img, _ := f.pick(map[string]any{"thumbnailUrl": cdn.URL + "/thumb.jpg", "mediaUrl": cdn.URL + "/media.png", "mediaType": "IMAGE", "thumbnail": emb})
	if img == nil || img.Source != "thumbnailUrl" || img.Mime != "image/jpeg" {
		t.Fatalf("1: %+v", img)
	}
	if cdn.count("/media.png") != 0 {
		t.Error("não deveria baixar mediaUrl se a thumbnailUrl serviu")
	}
	// 2) thumbnailUrl falha → mediaUrl (IMAGE)
	img, fails := f.pick(map[string]any{"thumbnailUrl": cdn.URL + "/nada.jpg", "mediaUrl": cdn.URL + "/media.png", "mediaType": "IMAGE", "thumbnail": emb})
	if img == nil || img.Source != "mediaUrl" || len(fails) != 1 {
		t.Fatalf("2: %+v %v", img, fails)
	}
	// 3) anúncio de VÍDEO: o mediaUrl nunca é baixado; cai para a miniatura incrustada
	img, _ = f.pick(map[string]any{"thumbnailUrl": cdn.URL + "/nada.jpg", "mediaUrl": cdn.URL + "/video.mp4", "mediaType": "VIDEO", "thumbnail": emb})
	if img == nil || img.Source != "thumbnail" || img.Ext != ".png" {
		t.Fatalf("3: %+v", img)
	}
	if n := cdn.count("/video.mp4"); n != 0 {
		t.Errorf("o vídeo foi baixado %d vez(es)", n)
	}
	// mediaType ausente: também não se baixa o mediaUrl
	_, _ = f.pick(map[string]any{"mediaUrl": cdn.URL + "/video.mp4"})
	if n := cdn.count("/video.mp4"); n != 0 {
		t.Errorf("sem mediaType IMAGE o mediaUrl foi baixado (%d)", n)
	}
	// 4) nada serve → nil
	if img, fails = f.pick(map[string]any{"thumbnailUrl": cdn.URL + "/page.html", "mediaUrl": cdn.URL + "/media.png", "mediaType": "VIDEO"}); img != nil {
		t.Fatalf("4: %+v", img)
	}
	if len(fails) != 1 {
		t.Errorf("4 fails: %v", fails)
	}
	// miniatura incrustada inválida (não é imagem / base64 ruim / grande demais)
	for name, enc := range map[string]string{
		"texto":  base64.StdEncoding.EncodeToString([]byte("hola")),
		"base64": "%%%",
		"grande": base64.StdEncoding.EncodeToString(append(append([]byte{}, jpegBytes...), bytes.Repeat([]byte{4}, adThumbMaxBytes)...)),
	} {
		if img, _ := f.pick(map[string]any{"thumbnail": enc}); img != nil {
			t.Errorf("miniatura %s aceita", name)
		}
	}
}

func TestMessageReferral_ThumbnailGreetingProduct(t *testing.T) {
	msg := adMessage()
	ad := msg.ExtendedTextMessage.ContextInfo.ExternalAdReply
	ad.Thumbnail = jpegBytes
	ad.GreetingMessageBody = proto.String("¡Hola! ¿En qué te ayudamos?")
	ad.ProductID = proto.String("SKU-9")
	ad.OriginalImageURL = proto.String("https://scontent.xx.fbcdn.net/original-pesada.jpg")
	ref := messageReferral(msg)
	if got, _ := base64.StdEncoding.DecodeString(asStr(ref["thumbnail"])); !bytes.Equal(got, jpegBytes) {
		t.Errorf("thumbnail: %v", ref["thumbnail"])
	}
	if ref["greetingBody"] != "¡Hola! ¿En qué te ayudamos?" || ref["productId"] != "SKU-9" {
		t.Errorf("saludo/producto: %v %v", ref["greetingBody"], ref["productId"])
	}
	for k, v := range ref {
		if strings.Contains(asStr(v), "original-pesada") {
			t.Errorf("OriginalImageURL não deve ser usada (chave %s)", k)
		}
	}
	// miniatura acima de 200 KB: não entra
	ad.Thumbnail = bytes.Repeat([]byte{1}, adThumbMaxBytes+1)
	if _, ok := messageReferral(msg)["thumbnail"]; ok {
		t.Error("miniatura > 200 KB não deveria entrar")
	}
	ad.Thumbnail = nil
	if _, ok := messageReferral(msg)["thumbnail"]; ok {
		t.Error("sem miniatura não há chave")
	}
}

func TestFormatReferralNote_GreetingAndProduct(t *testing.T) {
	note := formatReferralNote(map[string]any{"ctwaClid": "C", "greetingBody": "Hola\n    ¿qué tal?", "productId": "SKU-9"})
	for _, want := range []string{"• Saludo automático: Hola\n¿qué tal?", "• Producto (catálogo): SKU-9"} {
		if !strings.Contains(note, want) {
			t.Errorf("falta %q en %q", want, note)
		}
	}
	if n := formatReferralNote(map[string]any{"ctwaClid": "C"}); strings.Contains(n, "Saludo") || strings.Contains(n, "Producto") {
		t.Errorf("sem os campos não aparecem: %q", n)
	}
}

func TestReferralFilledKeys(t *testing.T) {
	got := referralFilledKeys(map[string]any{"ctwaClid": "x", "title": "  ", "mediaType": "VIDEO", "thumbnailUrl": "https://secreto"})
	if strings.Join(got, ",") != "ctwaClid,mediaType=VIDEO,thumbnailUrl" {
		t.Errorf("chaves: %v", got)
	}
	for _, k := range got {
		if strings.Contains(k, "secreto") || strings.Contains(k, "http") {
			t.Errorf("o log não deve levar valores: %s", k)
		}
	}
}

// ---- fluxo completo: execChatwootJob contra um Chatwoot de mentira ----

type cwPost struct {
	multipart bool
	private   bool
	content   string
	sourceID  string
	filename  string
	data      []byte
}

type adFakeCW struct {
	*httptest.Server
	mu         sync.Mutex
	posts      []cwPost
	failImages atomic.Bool // multipart em /messages responde 500
}

func (c *adFakeCW) all() []cwPost {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]cwPost(nil), c.posts...)
}

func newAdFakeCW(t *testing.T) *adFakeCW {
	c := &adFakeCW{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/contacts/search"):
			_, _ = w.Write([]byte(`{"payload":[{"id":5,"identifier":"5215550001234@s.whatsapp.net","phone_number":"+5215550001234"}]}`))
		case strings.HasSuffix(r.URL.Path, "/contacts/5/conversations"):
			_, _ = w.Write([]byte(`{"payload":[{"id":77,"inbox_id":7,"status":"open"}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/conversations/77/messages"):
			p := cwPost{}
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
				if c.failImages.Load() {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_ = r.ParseMultipartForm(32 << 20)
				p.multipart = true
				p.private = r.FormValue("private") == "true"
				p.content = r.FormValue("content")
				p.sourceID = r.FormValue("source_id")
				if fh := r.MultipartForm.File["attachments[]"]; len(fh) == 1 {
					p.filename = fh[0].Filename
					f, _ := fh[0].Open()
					p.data, _ = io.ReadAll(f)
					_ = f.Close()
				}
			} else {
				var b map[string]any
				_ = json.NewDecoder(r.Body).Decode(&b)
				p.private, _ = b["private"].(bool)
				p.content = asStr(b["content"])
				p.sourceID = asStr(b["source_id"])
			}
			c.mu.Lock()
			c.posts = append(c.posts, p)
			c.mu.Unlock()
			_, _ = w.Write([]byte(`{"id":900}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(c.Close)
	return c
}

// adJobEnv prepara CDN + Chatwoot de mentira, troca o baixador global e devolve a
// sessão (id único: o dedup do anúncio é global ao processo).
func adJobEnv(t *testing.T, id string) (*Session, ChatwootConfig, *adCDN, *adFakeCW) {
	cdn := newAdCDN(t)
	old := adFetcher
	adFetcher = cdn.fetcher()
	t.Cleanup(func() { adFetcher = old })
	cw := newAdFakeCW(t)
	s := &Session{id: id, log: slog.Default()}
	cfg := ChatwootConfig{URL: cw.URL, AccountID: 1, AccountToken: "t", InboxID: 7}
	return s, cfg, cdn, cw
}

func adJob(src, text string, ref map[string]any) cwJob {
	return cwJob{ChatID: "5215550001234@s.whatsapp.net", Phone: "5215550001234", Name: "Cliente", SourceID: src, Text: text, Referral: ref}
}

func adRef(cdn *adCDN, extra map[string]any) map[string]any {
	r := map[string]any{"ctwaClid": "CLID-" + cdn.URL, "sourceType": "ad", "title": "Mezcladora", "body": "Descripción", "thumbnailUrl": cdn.URL + "/thumb.jpg"}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

func TestExecJob_AdImageGoesInCustomerMessage(t *testing.T) {
	s, cfg, cdn, cw := adJobEnv(t, "ad-msg")
	ref := adRef(cdn, nil)
	if err := s.execChatwootJob(cfg, adJob("M1", "Hola, vi el anuncio", ref)); err != nil {
		t.Fatal(err)
	}
	posts := cw.all()
	if len(posts) != 2 {
		t.Fatalf("esperava nota + mensaje, vinieron %d: %+v", len(posts), posts)
	}
	note, msg := posts[0], posts[1]
	if !note.private || note.multipart || note.sourceID != "M1:ref" {
		t.Errorf("la nota va solo con texto: %+v", note)
	}
	if msg.private || !msg.multipart || msg.sourceID != "M1" || msg.filename != "anuncio.jpg" || !bytes.Equal(msg.data, jpegBytes) {
		t.Errorf("el mensaje debe llevar la imagen: %+v", msg)
	}
	if !strings.Contains(msg.content, "Desde el anuncio") || !strings.HasSuffix(msg.content, "Hola, vi el anuncio") {
		t.Errorf("contenido del mensaje: %q", msg.content)
	}

	// segundo mensaje del mismo anuncio: sin nota, sin línea, sin imagen
	hits := cdn.count("/thumb.jpg")
	if err := s.execChatwootJob(cfg, adJob("M2", "¿Precio?", ref)); err != nil {
		t.Fatal(err)
	}
	posts = cw.all()
	if len(posts) != 3 {
		t.Fatalf("el segundo mensaje debe ir solo: %+v", posts[2:])
	}
	if p := posts[2]; p.multipart || p.private || p.content != "¿Precio?" || p.sourceID != "M2" {
		t.Errorf("segundo mensaje: %+v", p)
	}
	if cdn.count("/thumb.jpg") != hits {
		t.Error("no debe volver a descargar la imagen del mismo anuncio")
	}

	// otro anuncio (otro clid) sí vuelve a llevar imagen
	ref2 := adRef(cdn, map[string]any{"ctwaClid": "OTRO"})
	if err := s.execChatwootJob(cfg, adJob("M3", "Otro anuncio", ref2)); err != nil {
		t.Fatal(err)
	}
	if p := cw.all()[len(cw.all())-1]; !p.multipart || p.sourceID != "M3" {
		t.Errorf("anuncio distinto: %+v", p)
	}
}

func TestExecJob_AdImageGoesOnNoteWhenCustomerHasOwnMedia(t *testing.T) {
	s, cfg, cdn, cw := adJobEnv(t, "ad-own-media")
	j := adJob("M1", "foto del cliente", adRef(cdn, nil))
	// media propia: MsgRaw presente (inválido a propósito, así la media no se baja y
	// el mensaje sale como texto; lo que se prueba es dónde va la imagen del anuncio)
	j.MsgRaw = json.RawMessage(`{}`)
	if err := s.execChatwootJob(cfg, j); err != nil {
		t.Fatal(err)
	}
	posts := cw.all()
	if len(posts) != 2 {
		t.Fatalf("posts: %+v", posts)
	}
	if n := posts[0]; !n.private || !n.multipart || n.filename != "anuncio.jpg" || n.sourceID != "M1:ref" || !strings.Contains(n.content, "El contacto llegó por un anuncio") {
		t.Errorf("la imagen debe ir en la nota privada: %+v", n)
	}
	if m := posts[1]; m.multipart || m.private {
		t.Errorf("el mensaje del cliente no lleva la imagen del anuncio: %+v", m)
	}
}

func TestExecJob_AdImageOnNoteWhenNoText(t *testing.T) {
	s, cfg, cdn, cw := adJobEnv(t, "ad-notext")
	if err := s.execChatwootJob(cfg, adJob("M1", "", adRef(cdn, nil))); err != nil {
		t.Fatal(err)
	}
	posts := cw.all()
	if len(posts) != 1 || !posts[0].private || !posts[0].multipart {
		t.Fatalf("sin texto del cliente, la imagen va en la nota: %+v", posts)
	}
}

func TestExecJob_ImageUploadFailureNeverLosesCustomerMessage(t *testing.T) {
	s, cfg, cdn, cw := adJobEnv(t, "ad-fail")
	cw.failImages.Store(true)
	if err := s.execChatwootJob(cfg, adJob("M1", "Hola", adRef(cdn, nil))); err != nil {
		t.Fatalf("la falla de la imagen no debe fallar el job: %v", err)
	}
	var msg *cwPost
	for i, p := range cw.all() {
		if p.sourceID == "M1" {
			msg = &cw.all()[i]
		}
	}
	if msg == nil || msg.multipart || !strings.HasSuffix(msg.content, "Hola") || msg.private {
		t.Fatalf("el mensaje del cliente debe salir solo con texto: %+v", cw.all())
	}

	// lo mismo cuando la imagen iba en la nota (cliente con media propia): la nota sale en texto
	s2, cfg2, cdn2, cw2 := adJobEnv(t, "ad-fail-note")
	cw2.failImages.Store(true)
	j := adJob("N1", "foto", adRef(cdn2, nil))
	j.MsgRaw = json.RawMessage(`{}`)
	if err := s2.execChatwootJob(cfg2, j); err != nil {
		t.Fatal(err)
	}
	ps := cw2.all()
	if len(ps) != 2 || !ps[0].private || ps[0].multipart || ps[0].sourceID != "N1:ref" || ps[1].sourceID != "N1" {
		t.Fatalf("nota y mensaje deben salir en texto: %+v", ps)
	}
}

func TestExecJob_NoUsableImageSendsTextOnly(t *testing.T) {
	s, cfg, cdn, cw := adJobEnv(t, "ad-noimg")
	ref := adRef(cdn, map[string]any{"thumbnailUrl": cdn.URL + "/page.html", "mediaUrl": cdn.URL + "/video.mp4", "mediaType": "VIDEO"})
	if err := s.execChatwootJob(cfg, adJob("M1", "Hola", ref)); err != nil {
		t.Fatal(err)
	}
	posts := cw.all()
	if len(posts) != 2 || posts[0].multipart || posts[1].multipart || !strings.Contains(posts[1].content, "Desde el anuncio") {
		t.Fatalf("sin imagen todo sale solo con texto: %+v", posts)
	}
	if cdn.count("/video.mp4") != 0 {
		t.Error("el vídeo no se descarga nunca")
	}
}

func TestExecJob_EmbeddedThumbnailFallback(t *testing.T) {
	s, cfg, cdn, cw := adJobEnv(t, "ad-emb")
	ref := adRef(cdn, map[string]any{"thumbnailUrl": "", "thumbnail": base64.StdEncoding.EncodeToString(pngBytes)})
	delete(ref, "thumbnailUrl")
	if err := s.execChatwootJob(cfg, adJob("M1", "Hola", ref)); err != nil {
		t.Fatal(err)
	}
	posts := cw.all()
	if len(posts) != 2 || !posts[1].multipart || posts[1].filename != "anuncio.png" || !bytes.Equal(posts[1].data, pngBytes) {
		t.Fatalf("miniatura incrustada: %+v", posts)
	}
}

func TestExecJob_NotAdReferralNeverFetches(t *testing.T) {
	s, cfg, cdn, cw := adJobEnv(t, "ad-notad")
	ref := map[string]any{"entryPointSource": "click_to_chat_link", "thumbnailUrl": cdn.URL + "/thumb.jpg"}
	if err := s.execChatwootJob(cfg, adJob("M1", "Hola", ref)); err != nil {
		t.Fatal(err)
	}
	if cdn.count("/thumb.jpg") != 0 {
		t.Error("origen que no es anuncio no debe descargar nada")
	}
	for _, p := range cw.all() {
		if p.multipart {
			t.Errorf("sin imagen fuera de anuncios: %+v", p)
		}
	}
}

// O webhook genérico não leva a miniatura em base64; o job do Chatwoot sim.
func TestSummarizeMessage_ReferralWithoutThumbnail(t *testing.T) {
	msg := adMessage()
	ad := msg.ExtendedTextMessage.ContextInfo.ExternalAdReply
	ad.Thumbnail = jpegBytes
	ad.GreetingMessageBody = proto.String("Hola")
	ad.ProductID = proto.String("SKU-9")
	evt := &events.Message{Message: msg}
	pub := asMap(summarizeMessage(evt)["referral"])
	if pub == nil {
		t.Fatal("o webhook deve levar o referral")
	}
	if _, ok := pub["thumbnail"]; ok {
		t.Error("o webhook não deve levar thumbnail")
	}
	if pub["greetingBody"] != "Hola" || pub["productId"] != "SKU-9" || pub["ctwaClid"] == nil {
		t.Errorf("as demais chaves seguem no webhook: %v", pub)
	}
	if ref := messageReferral(msg); ref["thumbnail"] == nil {
		t.Error("o referral do job do Chatwoot conserva a thumbnail")
	}
}
