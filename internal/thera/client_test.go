package thera

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestClient aponta o cliente para um servidor fake com o mesmo formato de
// URL do coletor (…/notifications/<segredo>/dao).
func newTestClient(t *testing.T, h http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New(srv.URL+"/api/controlid/notifications/seg/dao", &http.Client{Timeout: 5 * time.Second}), srv
}

// O polling anuncia ack=1, cmds=1 e a versão (url-escaped) e entende a lista
// "commands" com payload cru.
func TestGetCommandsSendsQueryAndParsesCommands(t *testing.T) {
	var gotPath string
	var gotQuery map[string][]string
	var rawQuery string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.Query()
		rawQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"pendingFullSync":{"startId":5,"fromUnix":1,"toUnix":2,"commandId":"fs1"},
			"commands":[{"commandId":"ck1","type":"ler_usuarios","payload":{}},
			            {"commandId":"ck2","type":"remover_usuario","payload":{"matricula":"001","x":{"y":[1,2]}}}]}`))
	})
	out, err := c.GetCommands(context.Background(), "v1.2.3+rc 1&x")
	if err != nil {
		t.Fatalf("GetCommands: %v", err)
	}
	if gotPath != "/api/controlid/notifications/seg/commands" {
		t.Errorf("path inesperado: %s", gotPath)
	}
	if gotQuery["ack"][0] != "1" || gotQuery["cmds"][0] != "1" || gotQuery["v"][0] != "v1.2.3+rc 1&x" {
		t.Errorf("query inesperada: %v", gotQuery)
	}
	if !strings.HasPrefix(rawQuery, "ack=1&cmds=1&v=") || strings.Contains(rawQuery, " ") {
		t.Errorf("query crua deveria ser ack=1&cmds=1&v=<escapada>, veio %q", rawQuery)
	}
	if out.PendingFullSync == nil || out.PendingFullSync.StartID != 5 || out.PendingFullSync.CommandID != "fs1" {
		t.Errorf("pendingFullSync inesperado: %+v", out.PendingFullSync)
	}
	if len(out.Commands) != 2 || out.Commands[0].CommandID != "ck1" || out.Commands[0].Type != "ler_usuarios" ||
		out.Commands[1].Type != "remover_usuario" {
		t.Fatalf("commands inesperados: %+v", out.Commands)
	}
	var p map[string]any
	if err := json.Unmarshal(out.Commands[1].Payload, &p); err != nil || p["matricula"] != "001" {
		t.Errorf("payload cru inesperado: %s (%v)", out.Commands[1].Payload, err)
	}
}

// Servidor antigo: sem "commands" (ou null) — continua funcionando, lista vazia.
func TestGetCommandsWithoutCommandsField(t *testing.T) {
	for _, body := range []string{`{"pendingFullSync":null}`, `{"pendingFullSync":null,"commands":null}`, `{"commands":[]}`} {
		c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
		out, err := c.GetCommands(context.Background(), "dev")
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if out.PendingFullSync != nil || len(out.Commands) != 0 {
			t.Errorf("%s: esperava nada pendente, veio %+v", body, out)
		}
	}
}

// Ack genérico: result aninhado vai como veio; sem result/erro, as chaves somem.
// O ack tipado do refill com result nil NÃO manda "result": null.
func TestAckCommandAnyAndTypedBodies(t *testing.T) {
	var bodies []map[string]any
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/commands/ack") {
			t.Errorf("rota inesperada: %s %s", r.Method, r.URL.Path)
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	ctx := context.Background()
	if err := c.AckCommandAny(ctx, "ck1", AckDone, map[string]any{"total": 1, "usuarios": []any{map[string]any{"userId": "12"}}}, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.AckCommandAny(ctx, "ck2", AckFailed, nil, "deu ruim"); err != nil {
		t.Fatal(err)
	}
	if err := c.AckCommand(ctx, "fs1", AckRunning, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.AckCommandAny(ctx, "", AckDone, nil, ""); err != nil || len(bodies) != 3 {
		t.Fatalf("ack sem commandId deveria ser no-op: err=%v n=%d", err, len(bodies))
	}
	res, _ := bodies[0]["result"].(map[string]any)
	us, _ := res["usuarios"].([]any)
	if bodies[0]["commandId"] != "ck1" || bodies[0]["status"] != "done" || len(us) != 1 {
		t.Errorf("ack done inesperado: %+v", bodies[0])
	}
	if _, has := bodies[0]["error"]; has {
		t.Errorf("ack done não deveria ter error: %+v", bodies[0])
	}
	if bodies[1]["error"] != "deu ruim" {
		t.Errorf("ack failed sem error: %+v", bodies[1])
	}
	if _, has := bodies[1]["result"]; has {
		t.Errorf("ack failed sem result não deveria mandar a chave: %+v", bodies[1])
	}
	if _, has := bodies[2]["result"]; has {
		t.Errorf("ack tipado com nil não deveria mandar result: %+v", bodies[2])
	}
}

func TestAckCommandAnyNon2xxIsError(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	if err := c.AckCommandAny(context.Background(), "ck1", AckDone, nil, ""); err == nil {
		t.Fatal("500 no ack deveria virar erro (o coletor retenta)")
	}
}
