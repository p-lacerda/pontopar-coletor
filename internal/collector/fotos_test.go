package collector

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

// theraFotos é um Thera falso que guarda os corpos recebidos em /access_photo.
type theraFotos struct {
	srv   *httptest.Server
	mu    sync.Mutex
	fotos []map[string]string
}

func newTheraFotos() *theraFotos {
	tf := &theraFotos{}
	tf.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_photo") {
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			tf.mu.Lock()
			tf.fotos = append(tf.fotos, b)
			tf.mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	return tf
}

func (tf *theraFotos) recebidas() []map[string]string {
	tf.mu.Lock()
	defer tf.mu.Unlock()
	return append([]map[string]string(nil), tf.fotos...)
}

func postMonitor(h http.Handler, remote, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.RemoteAddr = remote
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestFotoDoAparelhoVaiAoTheraComMatricula(t *testing.T) {
	dev := fakeDevice(t, nil, map[string]string{"100": "0001"})
	defer dev.Close()
	tf := newTheraFotos()
	defer tf.srv.Close()
	c, _, _ := newTestCollector(t, dev.URL, tf.srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.device.EnsureSession(ctx); err != nil {
		t.Fatal(err)
	}
	c.device.ResolveRegistrations(ctx, []string{"100"})

	fila := make(chan fotoPendente, fotoFila)
	go c.enviarFotos(ctx, fila)
	h := c.monitorHandler(fila)

	// valores como o iDFace manda (strings) e um número no device_id
	rec := postMonitor(h, "127.0.0.1:5000", "/api/notifications/access_photo",
		`{"device_id":4409419584542362,"time":"1765704000","portal_id":"1","identifier_id":"0","event":"7","user_id":"100","access_photo":"/9j/4AAQSkZJRg=="}`)
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var got []map[string]string
	for i := 0; i < 50 && len(got) == 0; i++ {
		time.Sleep(20 * time.Millisecond)
		got = tf.recebidas()
	}
	if len(got) != 1 {
		t.Fatalf("Thera recebeu %d fotos, queria 1", len(got))
	}
	f := got[0]
	if f["registration"] != "0001" || f["user_id"] != "100" || f["time"] != "1765704000" || f["device_id"] != "4409419584542362" || f["access_photo"] != "/9j/4AAQSkZJRg==" {
		t.Fatalf("corpo errado: %v", f)
	}
	if c.FotosEnviadas() != 1 {
		t.Fatalf("contador %d", c.FotosEnviadas())
	}
}

func TestFotoSemPessoaOuSemImagemNaoVai(t *testing.T) {
	tf := newTheraFotos()
	defer tf.srv.Close()
	c, _, _ := newTestCollector(t, "http://127.0.0.1:1", tf.srv.URL)
	fila := make(chan fotoPendente, fotoFila)
	h := c.monitorHandler(fila)
	for _, body := range []string{
		`{"time":"1765704000","user_id":"0","access_photo":"/9j/xx"}`, // não identificado
		`{"time":"1765704000","user_id":"100","access_photo":""}`,     // sem foto
		`{"user_id":"100","access_photo":"/9j/xx"}`,                   // sem instante
		`não é json`,
	} {
		if rec := postMonitor(h, "127.0.0.1:5000", "/api/notifications/access_photo", body); rec.Code != 200 {
			t.Fatalf("status %d para %s", rec.Code, body)
		}
	}
	if len(fila) != 0 {
		t.Fatalf("%d fotos na fila, queria 0", len(fila))
	}
}

func TestReceptorSoAceitaOAparelho(t *testing.T) {
	c, _, _ := newTestCollector(t, "http://127.0.0.1:1", "http://127.0.0.1:1")
	c.cfg.DeviceIp = "192.168.0.140"
	h := c.monitorHandler(make(chan fotoPendente, 1))
	if rec := postMonitor(h, "192.168.0.99:4000", "/api/notifications/access_photo", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("outro IP: status %d, queria 403", rec.Code)
	}
	if rec := postMonitor(h, "192.168.0.140:4000", "/api/notifications/device_is_alive", `{}`); rec.Code != 200 {
		t.Fatalf("aparelho: status %d, queria 200", rec.Code)
	}
}

func TestDaoDoAparelhoAcordaAColeta(t *testing.T) {
	c, _, _ := newTestCollector(t, "http://127.0.0.1:1", "http://127.0.0.1:1")
	h := c.monitorHandler(make(chan fotoPendente, 1))
	postMonitor(h, "127.0.0.1:4000", "/api/notifications/dao", `{"object_changes":[]}`)
	select {
	case <-c.wake:
	default:
		t.Fatal("o dao do Monitor não acordou a coleta")
	}
}

func TestSetMonitorApontaOAparelhoParaOColetor(t *testing.T) {
	var mu sync.Mutex
	var corpo map[string]map[string]string
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/login.fcgi"):
			_, _ = w.Write([]byte(`{"session":"sess"}`))
		case strings.HasPrefix(r.URL.Path, "/set_configuration.fcgi"):
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(b, &corpo)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer dev.Close()
	c, _, _ := newTestCollector(t, dev.URL, "http://127.0.0.1:1")
	ctx := context.Background()
	if err := c.device.Login(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.device.SetMonitor(ctx, "192.168.0.50", 47115, monitorPath, true); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	m := corpo["monitor"]
	if m["hostname"] != "192.168.0.50" || m["port"] != "47115" || m["path"] != "api/notifications" || m["enable_photo_upload"] != "1" {
		t.Fatalf("monitor errado: %v", m)
	}
}

func TestPortaDoReceptor(t *testing.T) {
	c, _, _ := newTestCollector(t, "http://127.0.0.1:1", "http://127.0.0.1:1")
	if p := c.cfg.MonitorPortOr(); p != 47115 {
		t.Fatalf("padrão %d", p)
	}
	c.cfg.MonitorPort = -1
	if c.fotosLigadas() {
		t.Fatal("porta negativa devia desligar as fotos")
	}
	c.cfg.MonitorPort = 0
	c.cfg.Facial.IdentificationDistanceCm = 50
	c.cfg.Facial.EnablePhotoUpload = false
	if c.fotosLigadas() {
		t.Fatal("enablePhotoUpload=false devia desligar as fotos")
	}
}
