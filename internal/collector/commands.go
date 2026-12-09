package collector

// COMANDOS REMOTOS GENÉRICOS: o Thera enfileira comandos (ler/cadastrar/remover
// usuário, puxar foto, acertar relógio, status, chamada crua ao aparelho...) e o
// coletor os recebe no mesmo polling do /commands que já traz o refill.
//
// Protocolo (por comando, EM ORDEM e sincronamente dentro do polling, antes do
// pendingFullSync):
//
//	ack "running" → executa (timeout 3 min) → ack "done" com result
//	                                       ou "failed" com error (+ result opcional)
//
// Um comando que entra em pânico não derruba o coletor (recover → failed).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/p-lacerda/pontopar-coletor/internal/idface"
	"github.com/p-lacerda/pontopar-coletor/internal/thera"
)

// commandTimeout é o tempo máximo de UM comando remoto (o polling fica parado
// enquanto ele roda, então não pode ser longo).
const commandTimeout = 3 * time.Minute

// commandAckTimeout limita o ack final; usa contexto próprio para o Thera saber
// do resultado mesmo se o coletor estiver desligando.
const commandAckTimeout = 30 * time.Second

// Limites da foto aceita em cadastrar_usuario (mesmo teto do GetBinary/GetUserImage).
const (
	minFotoBytes = 100
	maxFotoBytes = 2 << 20
)

// commandHandler executa um tipo de comando. Devolve o result (qualquer valor
// serializável) e, em falha, o erro — o result ainda vai no ack "failed" se não
// for nil.
type commandHandler func(c *Collector, ctx context.Context, payload json.RawMessage) (any, error)

// commandHandlers é a tabela de despacho por "type".
var commandHandlers = map[string]commandHandler{
	"ler_usuarios":      (*Collector).cmdLerUsuarios,
	"cadastrar_usuario": (*Collector).cmdCadastrarUsuario,
	"remover_usuario":   (*Collector).cmdRemoverUsuario,
	"desativar_usuario": func(c *Collector, ctx context.Context, p json.RawMessage) (any, error) {
		return c.cmdAtivacao(ctx, "desativar_usuario", p, false)
	},
	"ativar_usuario": func(c *Collector, ctx context.Context, p json.RawMessage) (any, error) {
		return c.cmdAtivacao(ctx, "ativar_usuario", p, true)
	},
	"puxar_foto":        (*Collector).cmdPuxarFoto,
	"sincronizar_agora": (*Collector).cmdSincronizarAgora,
	"acertar_relogio":   (*Collector).cmdAcertarRelogio,
	"status_aparelho":   (*Collector).cmdStatusAparelho,
	"comando_livre":     (*Collector).cmdComandoLivre,
}

// versionParam é a versão enviada ao Thera (v= e status). Vazia = "dev".
func (c *Collector) versionParam() string {
	if c.version == "" {
		return "dev"
	}
	return c.version
}

// versionLabel é a versão para mensagens humanas: "v1.2.3" (acrescenta o "v"
// quando o build veio sem), "dev" em build local.
func (c *Collector) versionLabel() string {
	v := c.versionParam()
	if v[0] >= '0' && v[0] <= '9' {
		return "v" + v
	}
	return v
}

// runRemoteCommands executa a lista de comandos EM ORDEM. Se o coletor começar a
// desligar no meio, para: os comandos ainda não iniciados ficam sem ack e o
// Thera os reentrega no próximo arranque.
func (c *Collector) runRemoteCommands(ctx context.Context, cmds []thera.RemoteCommand) {
	for _, cmd := range cmds {
		if ctx.Err() != nil {
			return
		}
		c.runRemoteCommand(ctx, cmd)
	}
}

// runRemoteCommand faz o ciclo completo de UM comando: ack running → executa →
// ack done/failed, e loga o desfecho.
func (c *Collector) runRemoteCommand(ctx context.Context, cmd thera.RemoteCommand) {
	id := strings.TrimSpace(cmd.CommandID)
	tipo := strings.TrimSpace(cmd.Type)
	if id == "" {
		// Sem commandId não há como confirmar: executar algo que o Thera nunca
		// verá concluído (e pode reentregar) é pior que ignorar.
		c.log.Errorf("comando do Thera sem commandId ignorado (tipo %q)", tipo)
		return
	}
	c.ackCommandAny(ctx, id, thera.AckRunning, nil, "")

	cctx, cancel := context.WithTimeout(ctx, commandTimeout)
	result, err := c.execCommand(cctx, tipo, cmd.Payload)
	timedOut := errors.Is(cctx.Err(), context.DeadlineExceeded)
	cancel()
	if err != nil {
		switch {
		case ctx.Err() != nil:
			err = fmt.Errorf("interrompido: o coletor está desligando (%v)", err)
		case timedOut:
			err = fmt.Errorf("tempo esgotado (%s): %v", commandTimeout, err)
		}
	}

	ackCtx, ackCancel := context.WithTimeout(context.Background(), commandAckTimeout)
	defer ackCancel()
	if err != nil {
		c.log.Infof("comando do Thera: %s (%s) → falhou: %v", tipo, id, err)
		c.ackCommandAny(ackCtx, id, thera.AckFailed, result, err.Error())
		return
	}
	c.log.Infof("comando do Thera: %s (%s) → ok", tipo, id)
	c.ackCommandAny(ackCtx, id, thera.AckDone, result, "")
}

// execCommand despacha pelo tipo e converte um pânico em erro (o coletor segue
// vivo; o comando vira "failed").
func (c *Collector) execCommand(ctx context.Context, tipo string, payload json.RawMessage) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			c.log.Errorf("pânico no comando %s: %v\n%s", tipo, r, debug.Stack())
			result = nil
			err = fmt.Errorf("erro interno do coletor ao executar o comando: %v", r)
		}
	}()
	h, ok := commandHandlers[tipo]
	if !ok {
		return nil, fmt.Errorf("tipo de comando %q não suportado por esta versão do coletor (%s)", tipo, c.versionLabel())
	}
	return h(c, ctx, payload)
}

// decodePayload decodifica o payload (objeto JSON) em dst. Ausente/null = {}.
// Erros viram mensagens em PT-BR para o RH ver no Thera.
func decodePayload(tipo string, raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("payload de %s inválido: esperado um objeto JSON", tipo)
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			return fmt.Errorf("payload de %s inválido: o campo %q veio como %s", tipo, te.Field, te.Value)
		}
		return fmt.Errorf("payload de %s inválido: %v", tipo, err)
	}
	return nil
}

// --- localização de usuário (remover/ativar/desativar/puxar_foto) ---

// userRefPayload identifica um usuário: userId (id interno do aparelho) tem
// prioridade; senão, matrícula. FlexStr aceita número ou string.
type userRefPayload struct {
	Matricula idface.FlexStr `json:"matricula"`
	UserID    idface.FlexStr `json:"userId"`
}

// cmdUser é a identificação de um usuário nos results.
type cmdUser struct {
	UserID    string `json:"userId"`
	Matricula string `json:"matricula"`
	Nome      string `json:"nome"`
}

func toCmdUser(u idface.UserSnapshot) cmdUser {
	return cmdUser{UserID: itoa(u.Id), Matricula: u.Registration, Nome: u.Name}
}

var errUsuarioNaoEncontrado = errors.New("usuário não encontrado no aparelho")

// locateUser acha o usuário no aparelho: por userId exato; senão por matrícula
// (0 → não encontrado; mais de 1 → ambíguo, exige userId).
func (c *Collector) locateUser(ctx context.Context, ref userRefPayload) (idface.UserSnapshot, error) {
	mat := strings.TrimSpace(string(ref.Matricula))
	uid := strings.TrimSpace(string(ref.UserID))
	if mat == "" && uid == "" {
		return idface.UserSnapshot{}, errors.New("informe matricula ou userId")
	}
	var id int64
	if uid != "" {
		n, err := strconv.ParseInt(uid, 10, 64)
		if err != nil || n <= 0 {
			return idface.UserSnapshot{}, fmt.Errorf("userId inválido: %q", uid)
		}
		id = n
	}
	users, err := c.device.ListUsers(ctx)
	if err != nil {
		return idface.UserSnapshot{}, err
	}
	if id != 0 {
		for _, u := range users {
			if u.Id == id {
				return u, nil
			}
		}
		return idface.UserSnapshot{}, errUsuarioNaoEncontrado
	}
	var found []idface.UserSnapshot
	for _, u := range users {
		if u.Registration == mat {
			found = append(found, u)
		}
	}
	switch len(found) {
	case 0:
		return idface.UserSnapshot{}, errUsuarioNaoEncontrado
	case 1:
		return found[0], nil
	default:
		return idface.UserSnapshot{}, fmt.Errorf("mais de um usuário com a matrícula %s no aparelho; use userId", mat)
	}
}

// --- 1. ler_usuarios ---

type usuarioLido struct {
	UserID    string `json:"userId"`
	Matricula string `json:"matricula"`
	Nome      string `json:"nome"`
	Ativo     bool   `json:"ativo"`
	TemFoto   bool   `json:"temFoto"`
	Inicio    int64  `json:"inicio"`
	Fim       int64  `json:"fim"`
}

type lerUsuariosResult struct {
	Total             int           `json:"total"`
	Usuarios          []usuarioLido `json:"usuarios"`
	ObservacaoEnviada bool          `json:"observacaoEnviada"`
}

func (c *Collector) cmdLerUsuarios(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := decodePayload("ler_usuarios", payload, &struct{}{}); err != nil {
		return nil, err
	}
	users, err := c.device.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	// Best-effort: atualiza no Thera a lista do que está no aparelho (pendentes).
	obsErr := c.thera.PostSyncResult(ctx, syncObservations(users))
	if obsErr != nil {
		c.log.Errorf("ler_usuarios: observação não enviada ao Thera: %v", obsErr)
	}
	out := lerUsuariosResult{Total: len(users), Usuarios: make([]usuarioLido, 0, len(users)), ObservacaoEnviada: obsErr == nil}
	for _, u := range users {
		out.Usuarios = append(out.Usuarios, usuarioLido{
			UserID: itoa(u.Id), Matricula: u.Registration, Nome: u.Name,
			Ativo: u.Enabled, TemFoto: u.ImageRegistered, Inicio: u.BeginTime, Fim: u.EndTime,
		})
	}
	return out, nil
}

// --- 2. cadastrar_usuario ---

type cadastrarPayload struct {
	Matricula  idface.FlexStr `json:"matricula"`
	Nome       string         `json:"nome"`
	Ativo      *bool          `json:"ativo"`
	FotoBase64 *string        `json:"fotoBase64"`
}

type cadastrarResult struct {
	cmdUser
	Ativo   bool `json:"ativo"`
	TemFoto bool `json:"temFoto"`
	Criado  bool `json:"criado"`
}

// decodeFoto tira o prefixo data:...;base64, (se houver), ignora espaços/quebras
// de linha e valida o tamanho (100 B a 2 MB).
func decodeFoto(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(strings.ToLower(s), "data:") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 || !strings.HasSuffix(strings.ToLower(s[:comma]), ";base64") {
			return nil, errors.New("fotoBase64 inválida: data URL precisa ser data:image/...;base64,")
		}
		s = s[comma+1:]
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		// Aceita também base64 sem o "=" de padding.
		if raw, rawErr := base64.RawStdEncoding.DecodeString(s); rawErr == nil {
			data, err = raw, nil
		}
	}
	if err != nil {
		return nil, errors.New("fotoBase64 inválida: não é base64")
	}
	if len(data) < minFotoBytes || len(data) > maxFotoBytes {
		return nil, fmt.Errorf("foto com %d bytes; o aceito é de 100 B a 2 MB", len(data))
	}
	return data, nil
}

func (c *Collector) cmdCadastrarUsuario(ctx context.Context, payload json.RawMessage) (any, error) {
	var p cadastrarPayload
	if err := decodePayload("cadastrar_usuario", payload, &p); err != nil {
		return nil, err
	}
	mat := strings.TrimSpace(string(p.Matricula))
	nome := strings.TrimSpace(p.Nome)
	if mat == "" {
		return nil, errors.New("matricula é obrigatória")
	}
	if nome == "" {
		return nil, errors.New("nome é obrigatório")
	}
	ativo := true
	if p.Ativo != nil {
		ativo = *p.Ativo
	}
	var foto []byte
	if p.FotoBase64 != nil && strings.TrimSpace(*p.FotoBase64) != "" {
		img, err := decodeFoto(*p.FotoBase64)
		if err != nil {
			return nil, err
		}
		foto = img
	}

	before, err := c.device.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	var existingID int64
	for _, u := range before {
		if u.Registration == mat {
			existingID = u.Id
			break
		}
	}
	if err := c.device.UpsertUsers(ctx, []idface.User{{Registration: mat, Name: nome, Enabled: ativo, Image: foto}}, time.Now().Unix()); err != nil {
		return nil, err
	}

	after, err := c.device.ListUsers(ctx)
	if err != nil {
		return nil, fmt.Errorf("usuário gravado, mas não consegui reler o aparelho: %w", err)
	}
	// O mesmo id de antes (atualização) ou, num cadastro novo, o maior id com a
	// matrícula (o aparelho numera em ordem crescente).
	var got *idface.UserSnapshot
	for i := range after {
		u := &after[i]
		if u.Registration != mat {
			continue
		}
		if existingID != 0 && u.Id == existingID {
			got = u
			break
		}
		if got == nil || u.Id > got.Id {
			got = u
		}
	}
	if got == nil {
		return nil, fmt.Errorf("usuário %s não apareceu no aparelho após o cadastro", mat)
	}
	return cadastrarResult{cmdUser: toCmdUser(*got), Ativo: got.Enabled, TemFoto: got.ImageRegistered, Criado: existingID == 0}, nil
}

// --- 3. remover_usuario ---

func (c *Collector) cmdRemoverUsuario(ctx context.Context, payload json.RawMessage) (any, error) {
	var p userRefPayload
	if err := decodePayload("remover_usuario", payload, &p); err != nil {
		return nil, err
	}
	u, err := c.locateUser(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := c.device.DeleteUser(ctx, u.Id); err != nil {
		return nil, err
	}
	return map[string]any{"removido": toCmdUser(u)}, nil
}

// --- 4. desativar_usuario / ativar_usuario ---

type ativacaoResult struct {
	cmdUser
	Ativo bool `json:"ativo"`
}

func (c *Collector) cmdAtivacao(ctx context.Context, tipo string, payload json.RawMessage, ativar bool) (any, error) {
	var p userRefPayload
	if err := decodePayload(tipo, payload, &p); err != nil {
		return nil, err
	}
	u, err := c.locateUser(ctx, p)
	if err != nil {
		return nil, err
	}
	// O iDFace não tem "ativo": end_time=0 libera; end_time=agora bloqueia.
	var endTime int64
	if !ativar {
		endTime = time.Now().Unix()
	}
	if err := c.device.SetUserEndTime(ctx, u.Id, endTime); err != nil {
		return nil, err
	}
	return ativacaoResult{cmdUser: toCmdUser(u), Ativo: ativar}, nil
}

// --- 5. puxar_foto ---

type puxarFotoPayload struct {
	userRefPayload
	SalvarNoThera bool `json:"salvarNoThera"`
}

type puxarFotoResult struct {
	cmdUser
	FotoBase64   string `json:"fotoBase64"`
	Bytes        int    `json:"bytes"`
	SalvoNoThera bool   `json:"salvoNoThera"`
	ErroSalvar   string `json:"erroSalvar,omitempty"`
}

func (c *Collector) cmdPuxarFoto(ctx context.Context, payload json.RawMessage) (any, error) {
	var p puxarFotoPayload
	if err := decodePayload("puxar_foto", payload, &p); err != nil {
		return nil, err
	}
	u, err := c.locateUser(ctx, p.userRefPayload)
	if err != nil {
		return nil, err
	}
	if !u.ImageRegistered {
		return nil, errors.New("usuário sem foto no aparelho")
	}
	img, err := c.device.GetUserImage(ctx, u.Id)
	if err != nil {
		return nil, err
	}
	out := puxarFotoResult{cmdUser: toCmdUser(u), FotoBase64: base64.StdEncoding.EncodeToString(img), Bytes: len(img)}
	if p.SalvarNoThera {
		if u.Registration == "" {
			out.ErroSalvar = "usuário sem matrícula no aparelho; foto não foi salva no Thera"
		} else if err := c.thera.PostFace(ctx, u.Registration, img); err != nil {
			// A foto foi lida: falhar o comando jogaria fora o que deu certo.
			out.ErroSalvar = err.Error()
		} else {
			out.SalvoNoThera = true
		}
	}
	return out, nil
}

// --- 6. sincronizar_agora ---

func (c *Collector) cmdSincronizarAgora(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := decodePayload("sincronizar_agora", payload, &struct{}{}); err != nil {
		return nil, err
	}
	n, err := c.syncUsersTracked(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"usuariosObservados": n}, nil
}

// --- 7. acertar_relogio ---

func (c *Collector) cmdAcertarRelogio(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := decodePayload("acertar_relogio", payload, &struct{}{}); err != nil {
		return nil, err
	}
	now := time.Now().Truncate(time.Second)
	if err := c.device.SyncClock(ctx, now); err != nil {
		return nil, err
	}
	c.lastClockSync = now
	return map[string]any{"horario": now.Format(time.RFC3339)}, nil
}

// --- 8. status_aparelho ---

type statusColetor struct {
	Versao              string  `json:"versao"`
	Cursor              int64   `json:"cursor"`
	RefillRodando       bool    `json:"refillRodando"`
	UltimaSincronizacao *string `json:"ultimaSincronizacao"`
	UltimoAcertoRelogio *string `json:"ultimoAcertoRelogio"`
}

type statusResult struct {
	Aparelho     json.RawMessage `json:"aparelho"` // nil => null
	ErroAparelho string          `json:"erroAparelho,omitempty"`
	Coletor      statusColetor   `json:"coletor"`
}

func rfc3339OrNil(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.Format(time.RFC3339)
	return &s
}

func (c *Collector) cmdStatusAparelho(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := decodePayload("status_aparelho", payload, &struct{}{}); err != nil {
		return nil, err
	}
	out := statusResult{Coletor: statusColetor{
		Versao:              c.versionParam(),
		Cursor:              c.cursor.Get(),
		RefillRodando:       c.fullSyncRunning.Load(),
		UltimaSincronizacao: rfc3339OrNil(c.lastSync),
		UltimoAcertoRelogio: rfc3339OrNil(c.lastClockSync),
	}}
	// Aparelho fora ainda é "done": o status do coletor por si já é útil.
	info, err := c.device.SystemInformation(ctx)
	if err != nil {
		out.ErroAparelho = err.Error()
	} else {
		out.Aparelho = info
	}
	return out, nil
}

// --- 9. comando_livre ---

// rawBlockedEndpoints derrubariam a sessão/senha do coletor: SEMPRE bloqueados.
var rawBlockedEndpoints = map[string]bool{
	"login.fcgi":        true,
	"logout.fcgi":       true,
	"change_login.fcgi": true,
}

// rawReadOnlyEndpoints são liberados sem permitirEscrita (só leitura).
var rawReadOnlyEndpoints = map[string]bool{
	"load_objects.fcgi":       true,
	"get_configuration.fcgi":  true,
	"system_information.fcgi": true,
	"user_list_images.fcgi":   true,
	"user_get_image.fcgi":     true,
	"session_is_valid.fcgi":   true,
}

type comandoLivrePayload struct {
	Endpoint        string                    `json:"endpoint"`
	Metodo          string                    `json:"metodo"`
	Corpo           json.RawMessage           `json:"corpo"`
	Query           map[string]idface.FlexStr `json:"query"`
	PermitirEscrita bool                      `json:"permitirEscrita"`
}

func (c *Collector) cmdComandoLivre(ctx context.Context, payload json.RawMessage) (any, error) {
	var p comandoLivrePayload
	if err := decodePayload("comando_livre", payload, &p); err != nil {
		return nil, err
	}
	// Defesa em profundidade: a API aplica as mesmas regras antes de enfileirar.
	endpoint := strings.TrimSpace(p.Endpoint)
	if endpoint == "" {
		return nil, errors.New("informe o endpoint (ex.: load_objects.fcgi)")
	}
	if !idface.ValidRawEndpoint(endpoint) {
		return nil, fmt.Errorf("endpoint inválido %q: use só o nome do .fcgi, em minúsculas (ex.: load_objects.fcgi)", endpoint)
	}
	if rawBlockedEndpoints[endpoint] {
		return nil, fmt.Errorf("o endpoint %s é bloqueado: derrubaria a sessão/senha do coletor", endpoint)
	}
	if !rawReadOnlyEndpoints[endpoint] && !p.PermitirEscrita {
		return nil, fmt.Errorf("o endpoint %s altera o aparelho e esta chave não tem a permissão devices:raw", endpoint)
	}
	metodo := strings.ToUpper(strings.TrimSpace(p.Metodo))
	if metodo == "" {
		metodo = http.MethodPost
	}
	if metodo != http.MethodPost && metodo != http.MethodGet {
		return nil, fmt.Errorf("metodo inválido %q (use POST ou GET)", p.Metodo)
	}
	var body []byte
	if corpo := bytes.TrimSpace(p.Corpo); metodo == http.MethodPost {
		body = []byte("{}")
		if len(corpo) > 0 && string(corpo) != "null" {
			body = corpo
		}
	}
	query := make(map[string]string, len(p.Query))
	for k, v := range p.Query {
		query[k] = string(v)
	}
	c.log.Infof("comando_livre: %s %s (escrita=%v)", metodo, endpoint, !rawReadOnlyEndpoints[endpoint])

	resp, err := c.device.RawCall(ctx, idface.RawRequest{Endpoint: endpoint, Method: metodo, Query: query, Body: body})
	if err != nil {
		return nil, err
	}
	// Passthrough: status não-2xx do aparelho continua "done".
	out := map[string]any{"status": resp.Status}
	if trimmed := bytes.TrimSpace(resp.Body); len(trimmed) > 0 && json.Valid(trimmed) {
		out["json"] = json.RawMessage(trimmed)
	} else {
		out["contentType"] = resp.ContentType
		out["base64"] = base64.StdEncoding.EncodeToString(resp.Body)
	}
	return out, nil
}
