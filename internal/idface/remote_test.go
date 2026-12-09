package idface

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSetUserEndTimeUsesModifyObjects(t *testing.T) {
	var path, sess string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session_is_valid.fcgi" {
			_, _ = w.Write([]byte(`{"session_is_valid":true}`))
			return
		}
		path, sess = r.URL.Path, r.URL.Query().Get("session")
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "admin", "admin", &http.Client{Timeout: 2 * time.Second}, nopLogger{})
	c.session = "sess"
	if err := c.SetUserEndTime(context.Background(), 12, 1700000000); err != nil {
		t.Fatalf("SetUserEndTime: %v", err)
	}
	if path != "/modify_objects.fcgi" || sess != "sess" {
		t.Fatalf("endpoint/sessão inesperados: %s session=%s", path, sess)
	}
	want := `{"object":"users","values":{"end_time":1700000000},"where":{"users":{"id":12}}}`
	got, _ := json.Marshal(body)
	if string(got) != want {
		t.Errorf("body:\n quero %s\n veio  %s", want, got)
	}
}

func TestModifyObjects401ClearsSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session_is_valid.fcgi" {
			_, _ = w.Write([]byte(`{"session_is_valid":true}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := New(srv.URL, "admin", "admin", &http.Client{Timeout: 2 * time.Second}, nopLogger{})
	c.session = "sess"
	if err := c.SetUserEndTime(context.Background(), 12, 0); err == nil {
		t.Fatal("401 deveria virar erro")
	}
	if c.Session() != "" {
		t.Error("401 deveria limpar a sessão (relogin no próximo uso)")
	}
}

func TestDeleteUserUsesDestroyObjects(t *testing.T) {
	var path string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session_is_valid.fcgi" {
			_, _ = w.Write([]byte(`{"session_is_valid":true}`))
			return
		}
		path = r.URL.Path
		body, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"changes":1}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "admin", "admin", &http.Client{Timeout: 2 * time.Second}, nopLogger{})
	c.session = "sess"
	if err := c.DeleteUser(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if path != "/destroy_objects.fcgi" || strings.TrimSpace(string(body)) != `{"object":"users","where":{"users":{"id":7}}}` {
		t.Errorf("destroy inesperado: %s %s", path, body)
	}
}

func TestSystemInformationReturnsRawJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/session_is_valid.fcgi":
			_, _ = w.Write([]byte(`{"session_is_valid":true}`))
		case "/system_information.fcgi":
			_, _ = w.Write([]byte(` {"uptime":{"days":1},"version":"5.0"} `))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "admin", "admin", &http.Client{Timeout: 2 * time.Second}, nopLogger{})
	c.session = "sess"
	info, err := c.SystemInformation(context.Background())
	if err != nil || string(info) != `{"uptime":{"days":1},"version":"5.0"}` {
		t.Fatalf("SystemInformation: %s %v", info, err)
	}
}

// RawCall: sessão do coletor sempre (a "session" do payload é ignorada), query
// escapada, corpo vazio vira {}, status não-2xx é passthrough.
func TestRawCallAddsSessionAndQuery(t *testing.T) {
	var got *http.Request
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session_is_valid.fcgi" {
			_, _ = w.Write([]byte(`{"session_is_valid":true}`))
			return
		}
		got = r
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("erro do aparelho"))
	}))
	defer srv.Close()
	c := New(srv.URL, "admin", "admin", &http.Client{Timeout: 2 * time.Second}, nopLogger{})
	c.session = "sess"
	resp, err := c.RawCall(context.Background(), RawRequest{Endpoint: "load_objects.fcgi", Query: map[string]string{"a b": "c&d", "SESSION": "roubada"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 400 || string(resp.Body) != "erro do aparelho" || resp.ContentType != "text/plain" {
		t.Errorf("resposta inesperada: %+v", resp)
	}
	q := got.URL.Query()
	if got.Method != http.MethodPost || q.Get("session") != "sess" || q.Get("a b") != "c&d" || q.Get("SESSION") != "" {
		t.Errorf("request inesperada: %s %s", got.Method, got.URL.RawQuery)
	}
	if string(body) != "{}" || got.Header.Get("Content-Type") != "application/json" {
		t.Errorf("corpo/ct inesperados: %q %q", body, got.Header.Get("Content-Type"))
	}
}

func TestRawCallRetriesOnceAfter401(t *testing.T) {
	var mu sync.Mutex
	var calls, logins int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/session_is_valid.fcgi":
			_, _ = w.Write([]byte(`{"session_is_valid":true}`))
		case "/login.fcgi":
			logins++
			_, _ = w.Write([]byte(`{"session":"nova"}`))
		case "/get_configuration.fcgi":
			calls++
			if r.Method != http.MethodGet {
				t.Errorf("método: quero GET, veio %s", r.Method)
			}
			if r.URL.Query().Get("session") != "nova" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"ok":1}`))
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "admin", "admin", &http.Client{Timeout: 2 * time.Second}, nopLogger{})
	c.session = "velha"
	resp, err := c.RawCall(context.Background(), RawRequest{Endpoint: "get_configuration.fcgi", Method: "get"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 200 || string(resp.Body) != `{"ok":1}` || calls != 2 || logins != 1 {
		t.Errorf("esperava 401 → relogin → 200: resp=%+v calls=%d logins=%d", resp, calls, logins)
	}
}

func TestRawCallRejectsBadEndpointAndHugeResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session_is_valid.fcgi" {
			_, _ = w.Write([]byte(`{"session_is_valid":true}`))
			return
		}
		_, _ = w.Write([]byte(strings.Repeat("x", 2048)))
	}))
	defer srv.Close()
	c := New(srv.URL, "admin", "admin", &http.Client{Timeout: 2 * time.Second}, nopLogger{})
	c.session = "sess"
	for _, ep := range []string{"../x.fcgi", "load_objects.fcgi?a=1", "Load.fcgi", "x.cgi", ""} {
		if _, err := c.RawCall(context.Background(), RawRequest{Endpoint: ep}); err == nil {
			t.Errorf("endpoint %q deveria ser recusado", ep)
		}
	}
	old := rawMaxResponse
	rawMaxResponse = 1024
	defer func() { rawMaxResponse = old }()
	if _, err := c.RawCall(context.Background(), RawRequest{Endpoint: "load_objects.fcgi"}); err == nil || !strings.Contains(err.Error(), "excede") {
		t.Errorf("resposta acima do limite deveria falhar, veio %v", err)
	}
}
