package collector

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p-lacerda/pontopar-coletor/internal/thera"
)

// devUser é um usuário do aparelho fake.
type devUser struct {
	ID    int64
	Reg   string
	Name  string
	Begin int64
	End   int64
}

// devReq registra uma chamada recebida pelo aparelho fake.
type devReq struct {
	Method string
	Path   string
	Query  url.Values
	Body   []byte
}

// cmdDevice simula o iDFace com estado (usuários e fotos) para os comandos
// remotos: load_objects, user_list_images, user_get_image, user_set_image,
// create_or_modify_objects, destroy_objects, modify_objects, set_system_time,
// system_information e set_configuration.
type cmdDevice struct {
	srv         *httptest.Server
	mu          sync.Mutex
	users       []devUser
	images      map[int64][]byte
	nextID      int64
	reqs        []devReq
	sysInfoFail bool
}

func newCmdDevice(t *testing.T, users []devUser, images map[int64][]byte) *cmdDevice {
	d := &cmdDevice{users: users, images: images, nextID: 100}
	if d.images == nil {
		d.images = map[int64][]byte{}
	}
	d.srv = httptest.NewServer(http.HandlerFunc(d.handle))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *cmdDevice) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reqs = append(d.reqs, devReq{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Body: body})
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	switch r.URL.Path {
	case "/login.fcgi":
		_, _ = w.Write([]byte(`{"session":"sess"}`))
	case "/session_is_valid.fcgi":
		_, _ = w.Write([]byte(`{"session_is_valid":true}`))
	case "/load_objects.fcgi":
		switch req["object"] {
		case "users":
			var reg string
			if where, ok := req["where"].([]any); ok && len(where) > 0 {
				if cond, ok := where[0].(map[string]any); ok && cond["field"] == "registration" {
					reg, _ = cond["value"].(string)
				}
			}
			out := []map[string]any{}
			for _, u := range d.users {
				if reg != "" && u.Reg != reg {
					continue
				}
				out = append(out, map[string]any{"id": u.ID, "registration": u.Reg, "name": u.Name, "begin_time": u.Begin, "end_time": u.End})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"users": out})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{fmt.Sprint(req["object"]): []any{}})
		}
	case "/user_list_images.fcgi":
		ids := []int64{}
		for id := range d.images {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		_ = json.NewEncoder(w).Encode(map[string]any{"user_ids": ids})
	case "/user_get_image.fcgi":
		id, _ := strconv.ParseInt(r.URL.Query().Get("user_id"), 10, 64)
		img, ok := d.images[id]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(img)
	case "/user_set_image.fcgi":
		id, _ := strconv.ParseInt(r.URL.Query().Get("user_id"), 10, 64)
		d.images[id] = body
		_, _ = w.Write([]byte(`{}`))
	case "/create_or_modify_objects.fcgi":
		values, _ := req["values"].([]any)
		for _, raw := range values {
			v, _ := raw.(map[string]any)
			u := devUser{Reg: fmt.Sprint(v["registration"]), Name: fmt.Sprint(v["name"])}
			if b, ok := v["begin_time"].(float64); ok {
				u.Begin = int64(b)
			}
			if e, ok := v["end_time"].(float64); ok {
				u.End = int64(e)
			}
			if id, ok := v["id"].(float64); ok {
				for i := range d.users {
					if d.users[i].ID == int64(id) {
						u.ID = d.users[i].ID
						d.users[i] = u
					}
				}
				continue
			}
			d.nextID++
			u.ID = d.nextID
			d.users = append(d.users, u)
		}
		_, _ = w.Write([]byte(`{}`))
	case "/destroy_objects.fcgi":
		id := whereUserID(req)
		kept := d.users[:0]
		for _, u := range d.users {
			if u.ID != id {
				kept = append(kept, u)
			}
		}
		d.users = kept
		delete(d.images, id)
		_, _ = w.Write([]byte(`{"changes":1}`))
	case "/modify_objects.fcgi":
		id := whereUserID(req)
		values, _ := req["values"].(map[string]any)
		for i := range d.users {
			if d.users[i].ID == id {
				if e, ok := values["end_time"].(float64); ok {
					d.users[i].End = int64(e)
				}
			}
		}
		_, _ = w.Write([]byte(`{"changes":1}`))
	case "/set_system_time.fcgi", "/set_configuration.fcgi":
		_, _ = w.Write([]byte(`{}`))
	case "/system_information.fcgi":
		if d.sysInfoFail {
			w.WriteHeader(500)
			return
		}
		_, _ = w.Write([]byte(`{"version":"5.11.0","uptime":{"days":3}}`))
	default:
		w.WriteHeader(404)
	}
}

// whereUserID lê {"where":{"users":{"id":N}}}.
func whereUserID(req map[string]any) int64 {
	where, _ := req["where"].(map[string]any)
	users, _ := where["users"].(map[string]any)
	id, _ := users["id"].(float64)
	return int64(id)
}

func (d *cmdDevice) requests(path string) []devReq {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []devReq
	for _, r := range d.reqs {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (d *cmdDevice) user(id int64) (devUser, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, u := range d.users {
		if u.ID == id {
			return u, true
		}
	}
	return devUser{}, false
}

// fakeJPEG gera n bytes que fazem as vezes de uma foto.
func fakeJPEG(n int) []byte {
	b := make([]byte, n)
	b[0], b[1] = 0xFF, 0xD8
	for i := 2; i < n; i++ {
		b[i] = byte(i)
	}
	return b
}

var cmdSeq int

// runCmd executa um comando como o polling faria e devolve o ack final. Confere
// que houve exatamente "running" seguido do final para aquele commandId.
func runCmd(t *testing.T, c *Collector, ft *fakeThera, tipo, payload string) (status string, result map[string]any, errMsg string) {
	t.Helper()
	cmdSeq++
	id := fmt.Sprintf("ck-%d", cmdSeq)
	var raw json.RawMessage
	if payload != "" {
		raw = json.RawMessage(payload)
	}
	c.runRemoteCommand(context.Background(), thera.RemoteCommand{CommandID: id, Type: tipo, Payload: raw})
	var mine []map[string]any
	for _, a := range ft.ackList() {
		if a["commandId"] == id {
			mine = append(mine, a)
		}
	}
	if len(mine) != 2 || mine[0]["status"] != "running" {
		t.Fatalf("%s: esperava acks running→final, veio %+v", tipo, mine)
	}
	final := mine[1]
	status, _ = final["status"].(string)
	result, _ = final["result"].(map[string]any)
	errMsg, _ = final["error"].(string)
	return status, result, errMsg
}

func mustDone(t *testing.T, status string, errMsg string) {
	t.Helper()
	if status != "done" {
		t.Fatalf("esperava done, veio %s (%s)", status, errMsg)
	}
}

func mustFail(t *testing.T, status, errMsg, want string) {
	t.Helper()
	if status != "failed" {
		t.Fatalf("esperava failed (%q), veio %s", want, status)
	}
	if !strings.Contains(errMsg, want) {
		t.Fatalf("erro: quero conter %q, veio %q", want, errMsg)
	}
}

func newCmdCollector(t *testing.T, dev *cmdDevice) (*Collector, *fakeThera) {
	t.Helper()
	ft := newFakeThera()
	t.Cleanup(ft.srv.Close)
	c, _, _ := newTestCollector(t, dev.srv.URL, ft.srv.URL)
	c.SetVersion("v1.4.0")
	return c, ft
}

// --- protocolo ---

// O polling anuncia cmds=1 e a versão; os comandos rodam EM ORDEM (running →
// done de cada um) e só DEPOIS o refill pendente começa.
func TestRemoteCommandsRunInOrderBeforePendingFullSync(t *testing.T) {
	dev := newCmdDevice(t, []devUser{{ID: 12, Reg: "001", Name: "Fulano"}}, nil)
	c, ft := newCmdCollector(t, dev)
	c.SetVersion("v1.4.0 beta+1")
	ft.cmds = `[{"commandId":"ck1","type":"ler_usuarios","payload":{}},
	            {"commandId":"ck2","type":"acertar_relogio","payload":null}]`
	ft.setPending(`{"startId":0,"fromUnix":0,"toUnix":0,"commandId":"fs1"}`)

	c.maybeRunQueuedFullSync(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for len(ft.ackList()) < 6 || c.FullSyncRunning() {
		if time.Now().After(deadline) {
			t.Fatalf("esperava 6 acks, veio %+v", ft.ackList())
		}
		time.Sleep(10 * time.Millisecond)
	}
	var seq []string
	for _, a := range ft.ackList() {
		seq = append(seq, fmt.Sprintf("%s:%s", a["commandId"], a["status"]))
	}
	want := "ck1:running ck1:done ck2:running ck2:done fs1:running fs1:done"
	if strings.Join(seq, " ") != want {
		t.Errorf("ordem dos acks:\n quero %s\n veio  %s", want, strings.Join(seq, " "))
	}
	ft.mu.Lock()
	q := ft.cmdQuery
	ft.mu.Unlock()
	if q.Get("ack") != "1" || q.Get("cmds") != "1" || q.Get("v") != "v1.4.0 beta+1" {
		t.Errorf("query do polling inesperada: %v", q)
	}
}

// Durante um refill o coletor nem consulta /commands (comportamento mantido).
func TestRemoteCommandsNotPolledDuringRefill(t *testing.T) {
	dev := newCmdDevice(t, nil, nil)
	c, ft := newCmdCollector(t, dev)
	ft.cmds = `[{"commandId":"ck1","type":"ler_usuarios","payload":{}}]`
	c.fullSyncRunning.Store(true)
	c.maybeRunQueuedFullSync(context.Background())
	c.fullSyncRunning.Store(false)
	if ft.cmdReads != 0 || len(ft.ackList()) != 0 {
		t.Fatalf("não deveria consultar nem executar durante o refill: leituras=%d acks=%v", ft.cmdReads, ft.ackList())
	}
}

// Sem commandId não há como confirmar: o comando é ignorado (nada executa).
func TestRemoteCommandWithoutIDIsIgnored(t *testing.T) {
	dev := newCmdDevice(t, []devUser{{ID: 12, Reg: "001", Name: "Fulano"}}, nil)
	c, ft := newCmdCollector(t, dev)
	c.runRemoteCommands(context.Background(), []thera.RemoteCommand{{Type: "remover_usuario", Payload: json.RawMessage(`{"matricula":"001"}`)}})
	if len(ft.ackList()) != 0 || len(dev.requests("/destroy_objects.fcgi")) != 0 {
		t.Fatal("comando sem commandId não deveria rodar nem confirmar")
	}
}

func TestUnknownCommandTypeFails(t *testing.T) {
	dev := newCmdDevice(t, nil, nil)
	c, ft := newCmdCollector(t, dev)
	c.SetVersion("3.1.0") // build sem o "v": a mensagem acrescenta
	st, _, msg := runCmd(t, c, ft, "formatar_aparelho", `{}`)
	mustFail(t, st, msg, `tipo de comando "formatar_aparelho" não suportado por esta versão do coletor (v3.1.0)`)
}

// Um comando que entra em pânico vira "failed" e o coletor segue vivo.
func TestCommandPanicBecomesFailed(t *testing.T) {
	commandHandlers["teste_panico"] = func(*Collector, context.Context, json.RawMessage) (any, error) {
		var m map[string]int
		m["boom"]++ // escrita em map nil: pânico de verdade
		return nil, nil
	}
	defer delete(commandHandlers, "teste_panico")
	dev := newCmdDevice(t, []devUser{{ID: 12, Reg: "001", Name: "Fulano"}}, nil)
	c, ft := newCmdCollector(t, dev)
	st, _, msg := runCmd(t, c, ft, "teste_panico", `{}`)
	mustFail(t, st, msg, "erro interno do coletor")
	st, res, msg := runCmd(t, c, ft, "ler_usuarios", `{}`)
	mustDone(t, st, msg)
	if res["total"] != float64(1) {
		t.Errorf("coletor deveria seguir funcionando depois do pânico: %+v", res)
	}
}

func TestMalformedPayloadFailsWithClearMessage(t *testing.T) {
	dev := newCmdDevice(t, nil, nil)
	c, ft := newCmdCollector(t, dev)
	st, _, msg := runCmd(t, c, ft, "cadastrar_usuario", `[1,2]`)
	mustFail(t, st, msg, "payload de cadastrar_usuario inválido: esperado um objeto JSON")
	st, _, msg = runCmd(t, c, ft, "cadastrar_usuario", `{"matricula":"1","nome":123}`)
	mustFail(t, st, msg, `o campo "nome" veio como number`)
	st, _, msg = runCmd(t, c, ft, "remover_usuario", `{}`)
	mustFail(t, st, msg, "informe matricula ou userId")
}

// --- 1. ler_usuarios ---

func TestCmdLerUsuarios(t *testing.T) {
	past := time.Now().Add(-time.Hour).Unix()
	dev := newCmdDevice(t, []devUser{
		{ID: 12, Reg: "001", Name: "Fulano"},
		{ID: 13, Reg: "002", Name: "Ciclano", Begin: 5, End: past},
	}, map[int64][]byte{12: fakeJPEG(200)})
	c, ft := newCmdCollector(t, dev)
	st, res, msg := runCmd(t, c, ft, "ler_usuarios", `{}`)
	mustDone(t, st, msg)
	us, _ := res["usuarios"].([]any)
	if res["total"] != float64(2) || len(us) != 2 || res["observacaoEnviada"] != true {
		t.Fatalf("result inesperado: %+v", res)
	}
	u0, u1 := us[0].(map[string]any), us[1].(map[string]any)
	if u0["userId"] != "12" || u0["matricula"] != "001" || u0["nome"] != "Fulano" || u0["ativo"] != true || u0["temFoto"] != true || u0["inicio"] != float64(0) || u0["fim"] != float64(0) {
		t.Errorf("usuário 12 inesperado: %+v", u0)
	}
	if u1["ativo"] != false || u1["temFoto"] != false || u1["inicio"] != float64(5) || u1["fim"] != float64(past) {
		t.Errorf("usuário 13 inesperado: %+v", u1)
	}
	if len(ft.syncResults) != 1 || len(ft.syncResults[0]) != 2 || ft.syncResults[0][0]["registration"] != "001" {
		t.Errorf("observação deveria ter ido ao Thera: %+v", ft.syncResults)
	}
	// Observação falhando: o comando ainda é done, com observacaoEnviada=false.
	ft.failSyncResult = true
	st, res, msg = runCmd(t, c, ft, "ler_usuarios", `null`)
	mustDone(t, st, msg)
	if res["observacaoEnviada"] != false {
		t.Errorf("observacaoEnviada deveria ser false: %+v", res)
	}
}

// --- 2. cadastrar_usuario ---

func TestCmdCadastrarUsuario(t *testing.T) {
	dev := newCmdDevice(t, []devUser{{ID: 12, Reg: "001", Name: "Fulano"}}, nil)
	c, ft := newCmdCollector(t, dev)
	foto := fakeJPEG(300)
	payload := fmt.Sprintf(`{"matricula":" 002 ","nome":" Beltrano ","fotoBase64":"data:image/jpeg;base64,%s"}`, base64.StdEncoding.EncodeToString(foto))
	st, res, msg := runCmd(t, c, ft, "cadastrar_usuario", payload)
	mustDone(t, st, msg)
	if res["matricula"] != "002" || res["nome"] != "Beltrano" || res["ativo"] != true || res["temFoto"] != true || res["criado"] != true || res["userId"] == "" {
		t.Fatalf("cadastro novo inesperado: %+v", res)
	}
	id, _ := strconv.ParseInt(res["userId"].(string), 10, 64)
	dev.mu.Lock()
	gotImg := dev.images[id]
	dev.mu.Unlock()
	if string(gotImg) != string(foto) {
		t.Errorf("a foto gravada no aparelho não confere (%d bytes)", len(gotImg))
	}

	// Já existe (por matrícula): atualiza, criado=false; ativo=false desativa.
	st, res, msg = runCmd(t, c, ft, "cadastrar_usuario", `{"matricula":"001","nome":"Fulano de Tal","ativo":false,"fotoBase64":null}`)
	mustDone(t, st, msg)
	if res["userId"] != "12" || res["criado"] != false || res["ativo"] != false || res["nome"] != "Fulano de Tal" {
		t.Fatalf("atualização inesperada: %+v", res)
	}
	if u, _ := dev.user(12); u.End == 0 || u.Name != "Fulano de Tal" {
		t.Errorf("usuário 12 no aparelho: %+v", u)
	}

	st, _, msg = runCmd(t, c, ft, "cadastrar_usuario", `{"matricula":"003","nome":"  "}`)
	mustFail(t, st, msg, "nome é obrigatório")
	st, _, msg = runCmd(t, c, ft, "cadastrar_usuario", `{"nome":"Sem Matrícula"}`)
	mustFail(t, st, msg, "matricula é obrigatória")
	st, _, msg = runCmd(t, c, ft, "cadastrar_usuario", `{"matricula":"003","nome":"X","fotoBase64":"`+base64.StdEncoding.EncodeToString(fakeJPEG(50))+`"}`)
	mustFail(t, st, msg, "foto com 50 bytes")
	st, _, msg = runCmd(t, c, ft, "cadastrar_usuario", `{"matricula":"003","nome":"X","fotoBase64":"%%%não-é-base64"}`)
	mustFail(t, st, msg, "fotoBase64 inválida")
	if _, ok := dev.user(102); ok { // 101 é o Beltrano criado acima
		t.Error("cadastro com payload inválido não deveria gravar nada")
	}
}

// --- 3. remover_usuario ---

func TestCmdRemoverUsuario(t *testing.T) {
	dev := newCmdDevice(t, []devUser{
		{ID: 12, Reg: "001", Name: "Fulano"},
		{ID: 20, Reg: "009", Name: "Gêmeo A"},
		{ID: 21, Reg: "009", Name: "Gêmeo B"},
	}, nil)
	c, ft := newCmdCollector(t, dev)

	st, res, msg := runCmd(t, c, ft, "remover_usuario", `{"matricula":"001"}`)
	mustDone(t, st, msg)
	rem, _ := res["removido"].(map[string]any)
	if rem["userId"] != "12" || rem["matricula"] != "001" || rem["nome"] != "Fulano" {
		t.Fatalf("result inesperado: %+v", res)
	}
	reqs := dev.requests("/destroy_objects.fcgi")
	if len(reqs) != 1 || strings.TrimSpace(string(reqs[0].Body)) != `{"object":"users","where":{"users":{"id":12}}}` || reqs[0].Query.Get("session") != "sess" {
		t.Fatalf("destroy inesperado: %+v", reqs)
	}
	if _, ok := dev.user(12); ok {
		t.Error("usuário 12 deveria ter saído do aparelho")
	}

	st, _, msg = runCmd(t, c, ft, "remover_usuario", `{"matricula":"009"}`)
	mustFail(t, st, msg, "mais de um usuário com a matrícula 009 no aparelho; use userId")
	st, _, msg = runCmd(t, c, ft, "remover_usuario", `{"matricula":"404"}`)
	mustFail(t, st, msg, "usuário não encontrado no aparelho")
	// userId não encontrado NÃO cai para a matrícula (poderia remover outro).
	st, _, msg = runCmd(t, c, ft, "remover_usuario", `{"userId":"999","matricula":"009"}`)
	mustFail(t, st, msg, "usuário não encontrado no aparelho")
	if len(dev.requests("/destroy_objects.fcgi")) != 1 {
		t.Fatal("falhas não deveriam ter chamado destroy")
	}

	// userId tem prioridade (resolve a matrícula duplicada); aceita número.
	st, res, msg = runCmd(t, c, ft, "remover_usuario", `{"userId":21,"matricula":"009"}`)
	mustDone(t, st, msg)
	if rem, _ := res["removido"].(map[string]any); rem["userId"] != "21" || rem["nome"] != "Gêmeo B" {
		t.Fatalf("removeu o usuário errado: %+v", res)
	}
	if _, ok := dev.user(20); !ok {
		t.Error("o outro usuário da matrícula 009 deveria continuar")
	}
}

// --- 4. desativar_usuario / ativar_usuario ---

func TestCmdDesativarEAtivarUsuario(t *testing.T) {
	dev := newCmdDevice(t, []devUser{{ID: 12, Reg: "001", Name: "Fulano"}}, nil)
	c, ft := newCmdCollector(t, dev)
	before := time.Now().Unix()
	st, res, msg := runCmd(t, c, ft, "desativar_usuario", `{"matricula":"001"}`)
	mustDone(t, st, msg)
	if res["userId"] != "12" || res["matricula"] != "001" || res["nome"] != "Fulano" || res["ativo"] != false {
		t.Fatalf("result inesperado: %+v", res)
	}
	reqs := dev.requests("/modify_objects.fcgi")
	if len(reqs) != 1 {
		t.Fatalf("esperava 1 modify_objects, veio %d", len(reqs))
	}
	var body struct {
		Object string                    `json:"object"`
		Values map[string]int64          `json:"values"`
		Where  map[string]map[string]int `json:"where"`
	}
	_ = json.Unmarshal(reqs[0].Body, &body)
	if body.Object != "users" || body.Values["end_time"] < before || body.Where["users"]["id"] != 12 {
		t.Fatalf("modify inesperado: %s", reqs[0].Body)
	}
	if u, _ := dev.user(12); u.End < before {
		t.Errorf("end_time no aparelho: %+v", u)
	}

	st, res, msg = runCmd(t, c, ft, "ativar_usuario", `{"userId":"12"}`)
	mustDone(t, st, msg)
	if res["ativo"] != true {
		t.Fatalf("result inesperado: %+v", res)
	}
	reqs = dev.requests("/modify_objects.fcgi")
	if len(reqs) != 2 || !strings.Contains(string(reqs[1].Body), `"values":{"end_time":0}`) {
		t.Fatalf("ativar deveria gravar end_time 0: %s", reqs[len(reqs)-1].Body)
	}
	if u, _ := dev.user(12); u.End != 0 {
		t.Errorf("usuário deveria estar ativo no aparelho: %+v", u)
	}
}

// --- 5. puxar_foto ---

func TestCmdPuxarFoto(t *testing.T) {
	foto := fakeJPEG(500)
	dev := newCmdDevice(t, []devUser{{ID: 12, Reg: "001", Name: "Fulano"}, {ID: 13, Reg: "002", Name: "Sem Foto"}}, map[int64][]byte{12: foto})
	c, ft := newCmdCollector(t, dev)

	st, res, msg := runCmd(t, c, ft, "puxar_foto", `{"matricula":"001","salvarNoThera":true}`)
	mustDone(t, st, msg)
	got, _ := base64.StdEncoding.DecodeString(res["fotoBase64"].(string))
	if string(got) != string(foto) || res["bytes"] != float64(500) || res["salvoNoThera"] != true || res["userId"] != "12" {
		t.Fatalf("result inesperado: %+v", res)
	}
	if _, has := res["erroSalvar"]; has {
		t.Errorf("sem erro, erroSalvar não deveria vir: %+v", res)
	}
	if len(ft.faces) != 1 || ft.faces[0]["registration"] != "001" || ft.faces[0]["imageBase64"] != res["fotoBase64"] {
		t.Fatalf("foto deveria ter ido ao Thera: %+v", ft.faces)
	}

	// Sem salvarNoThera: só devolve.
	st, res, msg = runCmd(t, c, ft, "puxar_foto", `{"userId":"12"}`)
	mustDone(t, st, msg)
	if res["salvoNoThera"] != false || len(ft.faces) != 1 {
		t.Errorf("não deveria salvar no Thera: %+v", res)
	}

	// Falha ao salvar no Thera NÃO falha o comando.
	ft.failFace = true
	st, res, msg = runCmd(t, c, ft, "puxar_foto", `{"matricula":"001","salvarNoThera":true}`)
	mustDone(t, st, msg)
	if res["salvoNoThera"] != false || !strings.Contains(fmt.Sprint(res["erroSalvar"]), "500") || res["fotoBase64"] == "" {
		t.Errorf("esperava foto + erroSalvar: %+v", res)
	}

	st, _, msg = runCmd(t, c, ft, "puxar_foto", `{"matricula":"002"}`)
	mustFail(t, st, msg, "usuário sem foto no aparelho")
}

// --- 6. sincronizar_agora ---

func TestCmdSincronizarAgora(t *testing.T) {
	dev := newCmdDevice(t, []devUser{{ID: 12, Reg: "001", Name: "Fulano"}}, nil)
	c, ft := newCmdCollector(t, dev)
	ft.manifest = `{"deviceId":"","users":[{"employeeId":"e1","name":"Fulano","registration":"001","enabled":true},
	                                      {"employeeId":"e2","name":"Novo","registration":"003","enabled":true}]}`
	st, res, msg := runCmd(t, c, ft, "sincronizar_agora", `{}`)
	mustDone(t, st, msg)
	if res["usuariosObservados"] != float64(2) {
		t.Fatalf("result inesperado: %+v", res)
	}
	if c.lastSync.IsZero() {
		t.Error("sucesso deveria atualizar lastSync")
	}

	// Erro na sincronização → failed (e lastSync não muda).
	last := c.lastSync
	ft.manifest = `{"deviceId":"999","users":[]}` // manifesto de outro aparelho
	st, _, msg = runCmd(t, c, ft, "sincronizar_agora", `{}`)
	mustFail(t, st, msg, "manifesto é do device 999")
	if !c.lastSync.Equal(last) {
		t.Error("falha não deveria atualizar lastSync")
	}
}

// --- 7. acertar_relogio ---

func TestCmdAcertarRelogio(t *testing.T) {
	dev := newCmdDevice(t, nil, nil)
	c, ft := newCmdCollector(t, dev)
	st, res, msg := runCmd(t, c, ft, "acertar_relogio", ``)
	mustDone(t, st, msg)
	h, err := time.Parse(time.RFC3339, fmt.Sprint(res["horario"]))
	if err != nil || time.Since(h) > time.Minute {
		t.Fatalf("horario inesperado: %+v (%v)", res, err)
	}
	if len(dev.requests("/set_system_time.fcgi")) != 1 {
		t.Error("deveria ter chamado set_system_time")
	}
	if !c.lastClockSync.Equal(h) {
		t.Errorf("lastClockSync %v deveria ser %v", c.lastClockSync, h)
	}
}

// --- 8. status_aparelho ---

func TestCmdStatusAparelho(t *testing.T) {
	dev := newCmdDevice(t, nil, nil)
	c, ft := newCmdCollector(t, dev)
	_ = c.cursor.Set(42)
	c.lastClockSync = time.Date(2026, 11, 16, 8, 0, 0, 0, time.Local)

	st, res, msg := runCmd(t, c, ft, "status_aparelho", `{}`)
	mustDone(t, st, msg)
	ap, _ := res["aparelho"].(map[string]any)
	col, _ := res["coletor"].(map[string]any)
	if ap["version"] != "5.11.0" || col["versao"] != "v1.4.0" || col["cursor"] != float64(42) || col["refillRodando"] != false {
		t.Fatalf("result inesperado: %+v", res)
	}
	if v, has := col["ultimaSincronizacao"]; !has || v != nil {
		t.Errorf("ultimaSincronizacao deveria ser null: %+v", col)
	}
	if col["ultimoAcertoRelogio"] != c.lastClockSync.Format(time.RFC3339) {
		t.Errorf("ultimoAcertoRelogio inesperado: %+v", col)
	}

	// Aparelho falhando: ainda done, com aparelho null e erroAparelho.
	dev.mu.Lock()
	dev.sysInfoFail = true
	dev.mu.Unlock()
	st, res, msg = runCmd(t, c, ft, "status_aparelho", `{}`)
	mustDone(t, st, msg)
	if v, has := res["aparelho"]; !has || v != nil || !strings.Contains(fmt.Sprint(res["erroAparelho"]), "500") {
		t.Fatalf("esperava aparelho null + erroAparelho: %+v", res)
	}
	if col, _ := res["coletor"].(map[string]any); col["versao"] != "v1.4.0" {
		t.Errorf("status do coletor deveria vir mesmo com o aparelho fora: %+v", res)
	}
}

// --- 9. comando_livre ---

func TestCmdComandoLivre(t *testing.T) {
	foto := fakeJPEG(256)
	dev := newCmdDevice(t, []devUser{{ID: 12, Reg: "001", Name: "Fulano"}}, map[int64][]byte{12: foto})
	c, ft := newCmdCollector(t, dev)

	t.Run("leitura liberada devolve json", func(t *testing.T) {
		st, res, msg := runCmd(t, c, ft, "comando_livre", `{"endpoint":"load_objects.fcgi","corpo":{"object":"users"},"query":{"extra":"a b","session":"roubada"}}`)
		mustDone(t, st, msg)
		js, _ := res["json"].(map[string]any)
		us, _ := js["users"].([]any)
		if res["status"] != float64(200) || len(us) != 1 {
			t.Fatalf("result inesperado: %+v", res)
		}
		reqs := dev.requests("/load_objects.fcgi")
		last := reqs[len(reqs)-1]
		if last.Method != http.MethodPost || last.Query.Get("session") != "sess" || last.Query.Get("extra") != "a b" || string(last.Body) != `{"object":"users"}` {
			t.Errorf("chamada ao aparelho inesperada: %+v body=%s", last, last.Body)
		}
	})

	t.Run("escrita sem permissão é negada", func(t *testing.T) {
		st, _, msg := runCmd(t, c, ft, "comando_livre", `{"endpoint":"set_configuration.fcgi","corpo":{"general":{}}}`)
		mustFail(t, st, msg, "o endpoint set_configuration.fcgi altera o aparelho e esta chave não tem a permissão devices:raw")
		if len(dev.requests("/set_configuration.fcgi")) != 0 {
			t.Error("escrita negada não pode chegar ao aparelho")
		}
	})

	t.Run("escrita permitida passa; corpo null vira {}", func(t *testing.T) {
		st, res, msg := runCmd(t, c, ft, "comando_livre", `{"endpoint":"set_configuration.fcgi","metodo":"post","corpo":null,"permitirEscrita":true}`)
		mustDone(t, st, msg)
		reqs := dev.requests("/set_configuration.fcgi")
		if res["status"] != float64(200) || len(reqs) != 1 || string(reqs[0].Body) != "{}" {
			t.Fatalf("escrita permitida inesperada: %+v %+v", res, reqs)
		}
	})

	t.Run("login.fcgi sempre bloqueado", func(t *testing.T) {
		logins := len(dev.requests("/login.fcgi"))
		for _, ep := range []string{"login.fcgi", "logout.fcgi", "change_login.fcgi"} {
			st, _, msg := runCmd(t, c, ft, "comando_livre", `{"endpoint":"`+ep+`","permitirEscrita":true}`)
			mustFail(t, st, msg, "o endpoint "+ep+" é bloqueado")
		}
		if len(dev.requests("/login.fcgi")) != logins || len(dev.requests("/logout.fcgi")) != 0 {
			t.Error("endpoint bloqueado não pode chegar ao aparelho")
		}
	})

	t.Run("resposta binária vai em base64", func(t *testing.T) {
		st, res, msg := runCmd(t, c, ft, "comando_livre", `{"endpoint":"user_get_image.fcgi","metodo":"GET","query":{"user_id":12,"get_timestamp":"0"}}`)
		mustDone(t, st, msg)
		got, _ := base64.StdEncoding.DecodeString(fmt.Sprint(res["base64"]))
		if res["status"] != float64(200) || res["contentType"] != "image/jpeg" || string(got) != string(foto) {
			t.Fatalf("result binário inesperado: status=%v ct=%v bytes=%d", res["status"], res["contentType"], len(got))
		}
		if _, has := res["json"]; has {
			t.Error("binário não deveria ter a chave json")
		}
		reqs := dev.requests("/user_get_image.fcgi")
		if last := reqs[len(reqs)-1]; last.Method != http.MethodGet || last.Query.Get("user_id") != "12" {
			t.Errorf("GET inesperado: %+v", last)
		}
	})

	t.Run("status não-2xx do aparelho é passthrough", func(t *testing.T) {
		st, res, msg := runCmd(t, c, ft, "comando_livre", `{"endpoint":"inexistente.fcgi","permitirEscrita":true}`)
		mustDone(t, st, msg)
		if res["status"] != float64(404) {
			t.Fatalf("esperava status 404 em done: %+v", res)
		}
	})

	t.Run("endpoint e método inválidos", func(t *testing.T) {
		st, _, msg := runCmd(t, c, ft, "comando_livre", `{"endpoint":"../load_objects.fcgi"}`)
		mustFail(t, st, msg, "endpoint inválido")
		st, _, msg = runCmd(t, c, ft, "comando_livre", `{"endpoint":"load_objects.fcgi","metodo":"DELETE"}`)
		mustFail(t, st, msg, "metodo inválido")
		st, _, msg = runCmd(t, c, ft, "comando_livre", `{}`)
		mustFail(t, st, msg, "informe o endpoint")
	})
}
