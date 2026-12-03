package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Imagem do anúncio (Click to WhatsApp) na primeira mensagem do cliente.
//
// Os links vêm DENTRO da mensagem do WhatsApp e um cliente poderia falsificá-los
// (SSRF, arquivos enormes, vídeo...). Por isso a descarga é restrita: só https,
// só hosts da Meta (também após cada redirecionamento), 10 s, 5 MB e só imagem.
// O vídeo do anúncio NUNCA é baixado. Os links da Meta vencem em dias: baixa-se
// na hora e o link não é guardado em lugar nenhum.

const (
	adImageTimeout     = 10 * time.Second
	adImageMaxBytes    = 5 << 20   // 5 MB
	adThumbMaxBytes    = 200 << 10 // miniatura incrustada: só até 200 KB (ver messageReferral)
	adImageMaxRedirect = 3
)

// adImageHosts: domínios (e subdomínios) de onde se aceita baixar a imagem.
var adImageHosts = []string{"fbcdn.net", "facebook.com", "cdninstagram.com", "whatsapp.net"}

// adImageHostAllowed aceita o domínio exato ou um subdomínio (com ponto: "evilfbcdn.net"
// não conta como fbcdn.net). IPs literais nunca casam.
func adImageHostAllowed(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, d := range adImageHosts {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// adImage é a imagem escolhida: bytes, tipo, extensão do arquivo e de onde saiu
// ("thumbnailUrl", "mediaUrl" ou "thumbnail").
type adImage struct {
	Data   []byte
	Mime   string
	Ext    string
	Source string
}

// adImageFetcher baixa as imagens. allow decide quais hosts valem (nos testes
// aceita o servidor local); client é copiado para impor timeout e redirecionamentos.
type adImageFetcher struct {
	client *http.Client
	allow  func(host string) bool
}

// adFetcher é o baixador de produção.
var adFetcher = newAdImageFetcher(http.DefaultClient, adImageHostAllowed)

func newAdImageFetcher(base *http.Client, allow func(string) bool) *adImageFetcher {
	c := *base
	c.Timeout = adImageTimeout
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > adImageMaxRedirect {
			return errors.New("redirecionamentos demais")
		}
		return checkAdImageURL(req.URL, allow)
	}
	return &adImageFetcher{client: &c, allow: allow}
}

// checkAdImageURL: https, sem credenciais e host permitido (vale também para cada
// redirecionamento; os testes passam um allow próprio que aceita o servidor local).
func checkAdImageURL(u *url.URL, allow func(string) bool) error {
	if u.Scheme != "https" {
		return errors.New("só https")
	}
	if u.User != nil {
		return errors.New("url com credenciais")
	}
	if !allow(u.Hostname()) {
		return errors.New("host fora da lista")
	}
	return nil
}

// fetch baixa uma URL de imagem com todas as restrições.
func (f *adImageFetcher) fetch(rawURL string) (*adImage, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, errors.New("url inválida")
	}
	if err := checkAdImageURL(u, f.allow); err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("url inválida")
	}
	req.Header.Set("Accept", "image/*")
	resp, err := f.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // o url.Error carrega a URL: não vai para o log
		}
		return nil, fmt.Errorf("descarga falhou: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http %d", resp.StatusCode)
	}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if !strings.HasPrefix(ct, "image/") || ct == "image/svg+xml" {
		return nil, fmt.Errorf("content-type %q não é imagem", ct)
	}
	if resp.ContentLength > adImageMaxBytes {
		return nil, errors.New("imagem acima de 5 MB")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, adImageMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("leitura falhou: %w", err)
	}
	if len(data) > adImageMaxBytes {
		return nil, errors.New("imagem acima de 5 MB")
	}
	return newAdImage(data, "")
}

// newAdImage valida os bytes (têm de ser imagem de verdade, não só o cabeçalho
// dizer) e define tipo e extensão.
func newAdImage(data []byte, source string) (*adImage, error) {
	if len(data) == 0 {
		return nil, errors.New("imagem vazia")
	}
	mime := strings.SplitN(http.DetectContentType(data), ";", 2)[0]
	ext := ""
	switch mime {
	case "image/jpeg":
		ext = ".jpg"
	case "image/png":
		ext = ".png"
	case "image/gif":
		ext = ".gif"
	case "image/webp":
		ext = ".webp"
	default:
		return nil, fmt.Errorf("conteúdo %q não é uma imagem aceita", mime)
	}
	return &adImage{Data: data, Mime: mime, Ext: ext, Source: source}, nil
}

// pick escolhe a imagem do anúncio, nesta ordem: thumbnailUrl (em anúncio de vídeo
// é um quadro do vídeo), mediaUrl só se mediaType for IMAGE, e a miniatura
// incrustada (sem descarga). Nunca baixa o vídeo. Devolve nil se nenhuma serve; fails
// lista por que cada opção foi descartada (sem URLs) para o log.
func (f *adImageFetcher) pick(ref map[string]any) (img *adImage, fails []string) {
	try := func(source, rawURL string) bool {
		if strings.TrimSpace(rawURL) == "" {
			return false
		}
		got, err := f.fetch(rawURL)
		if err != nil {
			fails = append(fails, source+": "+err.Error())
			return false
		}
		got.Source = source
		img = got
		return true
	}
	if try("thumbnailUrl", asStr(ref["thumbnailUrl"])) {
		return
	}
	if strings.EqualFold(asStr(ref["mediaType"]), "IMAGE") && try("mediaUrl", asStr(ref["mediaUrl"])) {
		return
	}
	if enc := asStr(ref["thumbnail"]); enc != "" {
		data, err := base64.StdEncoding.DecodeString(enc)
		if err == nil && len(data) > adThumbMaxBytes {
			err = errors.New("miniatura grande demais")
		}
		if err == nil {
			var got *adImage
			if got, err = newAdImage(data, "thumbnail"); err == nil {
				return got, fails
			}
		}
		fails = append(fails, "thumbnail: "+err.Error())
	}
	return nil, fails
}

// referralFilledKeys: só os NOMES das chaves do referral que chegaram preenchidas
// (e o mediaType), sem URLs nem textos, para o log de diagnóstico.
func referralFilledKeys(ref map[string]any) []string {
	keys := make([]string, 0, len(ref))
	for k, v := range ref {
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
			continue
		}
		if v == nil {
			continue
		}
		if k == "mediaType" {
			keys = append(keys, k+"="+asStr(v))
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// adLogger: o log da sessão (ou o padrão, em testes com Session vazia).
func (s *Session) adLogger() *slog.Logger {
	if s.log != nil {
		return s.log
	}
	return slog.Default()
}
