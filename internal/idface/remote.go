package idface

// Primitivas usadas pelos COMANDOS REMOTOS do Thera (remover/ativar/desativar
// usuário, status do aparelho e a chamada crua "comando_livre"). A política de
// quais endpoints podem ser chamados mora no coletor; aqui fica só a mecânica
// HTTP (sessão, 401/403, limite de leitura).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// rawEndpointRe é o formato aceito para o endpoint de uma chamada crua: só o
// nome do .fcgi, sem barra, ponto-ponto, query ou maiúsculas.
var rawEndpointRe = regexp.MustCompile(`^[a-z0-9_]+\.fcgi$`)

// ValidRawEndpoint diz se o endpoint tem o formato aceito por RawCall.
func ValidRawEndpoint(endpoint string) bool { return rawEndpointRe.MatchString(endpoint) }

// rawMaxResponse é o máximo lido da resposta de uma chamada crua (8 MB). É var
// só para os testes poderem reduzir.
var rawMaxResponse int64 = 8 << 20

// DeleteUser remove o usuário (e, pelo firmware, as relações dele) do aparelho:
// destroy_objects.fcgi com {"object":"users","where":{"users":{"id":ID}}}.
func (c *Client) DeleteUser(ctx context.Context, id int64) error {
	if id <= 0 {
		return fmt.Errorf("id de usuário inválido: %d", id)
	}
	if err := c.EnsureSession(ctx); err != nil {
		return err
	}
	return c.destroyObjects(ctx, "users", map[string]any{"field": "id", "operator": "=", "value": id})
}

// SetUserEndTime grava o end_time de um usuário (modify_objects.fcgi). O iDFace
// não tem campo "ativo": end_time=0 libera; end_time=agora desativa.
func (c *Client) SetUserEndTime(ctx context.Context, id, endTime int64) error {
	if id <= 0 {
		return fmt.Errorf("id de usuário inválido: %d", id)
	}
	if endTime < 0 {
		endTime = 0
	}
	if err := c.EnsureSession(ctx); err != nil {
		return err
	}
	return c.modifyObjects(ctx, "users", map[string]any{"end_time": endTime}, map[string]any{"id": id})
}

// SystemInformation devolve o JSON cru de system_information.fcgi (firmware,
// memória, rede, uptime...). Só leitura.
func (c *Client) SystemInformation(ctx context.Context) (json.RawMessage, error) {
	if err := c.EnsureSession(ctx); err != nil {
		return nil, err
	}
	data, status, err := c.postJSON(ctx, c.base+"/system_information.fcgi?session="+url.QueryEscape(c.Session()), "{}")
	if err != nil {
		return nil, fmt.Errorf("informações do aparelho: %w", err)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		c.ClearSession()
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("informações do aparelho respondeu %d: %s", status, strings.TrimSpace(string(data)))
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, fmt.Errorf("informações do aparelho: resposta não é JSON")
	}
	return json.RawMessage(trimmed), nil
}

// RawRequest é uma chamada crua a um .fcgi do aparelho.
type RawRequest struct {
	Endpoint string            // ex.: "load_objects.fcgi" (validado por ValidRawEndpoint)
	Method   string            // "POST" (default) ou "GET"
	Query    map[string]string // parâmetros extras; a chave "session" é ignorada
	Body     []byte            // corpo do POST (vazio => "{}"); ignorado no GET
}

// RawResponse é a resposta crua do aparelho (qualquer status).
type RawResponse struct {
	Status      int
	ContentType string
	Body        []byte
}

// RawCall faz a chamada crua com a sessão do coletor. Um status não-2xx NÃO é
// erro (é devolvido como veio); erro só para rede, endpoint inválido ou resposta
// maior que 8 MB. Em 401/403 limpa a sessão, reloga e tenta mais uma vez.
func (c *Client) RawCall(ctx context.Context, req RawRequest) (RawResponse, error) {
	if !ValidRawEndpoint(req.Endpoint) {
		return RawResponse{}, fmt.Errorf("endpoint inválido %q", req.Endpoint)
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodPost
	}
	if method != http.MethodPost && method != http.MethodGet {
		return RawResponse{}, fmt.Errorf("método %q não suportado (use POST ou GET)", req.Method)
	}
	body := req.Body
	if method == http.MethodPost && len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	}
	var out RawResponse
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.EnsureSession(ctx); err != nil {
			return RawResponse{}, err
		}
		q := url.Values{}
		for k, v := range req.Query {
			if strings.EqualFold(strings.TrimSpace(k), "session") {
				continue // a sessão é sempre a do coletor
			}
			q.Set(k, v)
		}
		q.Set("session", c.Session())
		target := c.base + "/" + req.Endpoint + "?" + q.Encode()

		var reader io.Reader
		if method == http.MethodPost {
			reader = bytes.NewReader(body)
		}
		hreq, err := http.NewRequestWithContext(ctx, method, target, reader)
		if err != nil {
			return RawResponse{}, err
		}
		if method == http.MethodPost {
			hreq.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(hreq)
		if err != nil {
			return RawResponse{}, fmt.Errorf("chamar %s: %w", req.Endpoint, err)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, rawMaxResponse+1))
		resp.Body.Close()
		if err != nil {
			return RawResponse{}, fmt.Errorf("ler resposta de %s: %w", req.Endpoint, err)
		}
		if int64(len(data)) > rawMaxResponse {
			limite := fmt.Sprintf("%d bytes", rawMaxResponse)
			if rawMaxResponse%(1<<20) == 0 {
				limite = fmt.Sprintf("%d MB", rawMaxResponse>>20)
			}
			return RawResponse{}, fmt.Errorf("resposta de %s excede %s", req.Endpoint, limite)
		}
		out = RawResponse{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: data}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			c.ClearSession()
			continue // 1 nova tentativa com sessão nova
		}
		return out, nil
	}
	return out, nil
}
