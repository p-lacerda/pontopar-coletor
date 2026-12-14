package collector

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Foto do momento da batida (Control iD `access_photo`).
//
// O aparelho NÃO guarda essa foto para ser lida depois: ele só a EMPURRA, na
// hora do reconhecimento, para o servidor configurado no Monitor
// (`monitor.hostname:port/path/access_photo`). O aparelho fica na rede local e a
// nuvem não o alcança, então quem recebe é o coletor: ele abre uma porta na LAN,
// aponta o Monitor do aparelho para si e repassa cada foto ao Thera (com a
// matrícula já traduzida), que a liga à batida pelo instante do evento.
//
// Tudo aqui é best-effort: foto perdida nunca atrapalha a importação fiscal das
// batidas, que continua pelo polling de access_logs.

const (
	monitorPath        = "api/notifications"
	monitorReapply     = 30 * time.Minute // reaplica a config (o aparelho pode ter sido resetado)
	fotoMaxBody        = 4 << 20          // JPEG em base64 do iDFace fica bem abaixo
	fotoFila           = 32               // fotos aguardando envio; cheia = descarta (memória fixa)
	fotoTentativas     = 3
	fotoMonitorTimeout = 10 * time.Second
)

type fotoPendente struct {
	body    []byte
	userID  string
	eventAt string
}

// localIPFor devolve o IP desta máquina na rota até o aparelho (sem enviar nada:
// um "dial" UDP só escolhe a interface).
func localIPFor(deviceHost string, port int) (string, error) {
	conn, err := net.DialTimeout("udp", net.JoinHostPort(deviceHost, strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr.IP == nil || addr.IP.IsLoopback() || addr.IP.IsUnspecified() {
		return "", errors.New("sem IP local na rota do aparelho")
	}
	return addr.IP.String(), nil
}

// fotosLigadas: o operador pode desligar o envio de fotos na config facial
// (distância preenchida + enablePhotoUpload=false) ou a porta (monitorPort<0).
func (c *Collector) fotosLigadas() bool {
	if c.cfg.MonitorPortOr() == 0 {
		return false
	}
	if c.cfg.Facial.IdentificationDistanceCm != 0 && !c.cfg.Facial.EnablePhotoUpload {
		return false
	}
	return true
}

// maybeConfigureMonitor aponta o Monitor do aparelho para este coletor quando
// ainda não foi feito, quando o IP desta máquina mudou ou a cada 30 min.
// Chamado no tick, com sessão do aparelho já válida.
func (c *Collector) maybeConfigureMonitor(ctx context.Context) {
	if !c.fotosLigadas() || !c.monitorOuvindo.Load() {
		return
	}
	ip, err := localIPFor(c.cfg.DeviceIp, c.cfg.Port())
	if err != nil {
		c.log.Errorf("fotos: não achei o IP desta máquina na rede do aparelho: %v", err)
		return
	}
	if ip == c.monitorHost && time.Since(c.monitorEm) < monitorReapply {
		return
	}
	porta := c.cfg.MonitorPortOr()
	if err := c.device.SetMonitor(ctx, ip, porta, monitorPath, true); err != nil {
		c.log.Errorf("fotos: não consegui apontar o Monitor do aparelho para %s:%d: %v", ip, porta, err)
		return
	}
	if ip != c.monitorHost {
		c.log.Infof("fotos: aparelho enviando a foto de cada batida para %s:%d", ip, porta)
	}
	c.monitorHost = ip
	c.monitorEm = time.Now()
}

// serveMonitor recebe as notificações do Monitor do aparelho até ctx acabar.
func (c *Collector) serveMonitor(ctx context.Context) {
	porta := c.cfg.MonitorPortOr()
	if !c.fotosLigadas() {
		return
	}
	abrirFirewall(porta, c.log)
	var ln net.Listener
	var err error
	for tent := 0; ; tent++ {
		ln, err = net.Listen("tcp", ":"+strconv.Itoa(porta))
		if err == nil {
			break
		}
		if tent == 0 {
			c.log.Errorf("fotos: porta %d ocupada (tenta de novo): %v", porta, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
	c.monitorOuvindo.Store(true)
	defer c.monitorOuvindo.Store(false)

	fila := make(chan fotoPendente, fotoFila)
	go c.enviarFotos(ctx, fila)

	srv := &http.Server{
		Handler:           c.monitorHandler(fila),
		ReadHeaderTimeout: fotoMonitorTimeout,
		ReadTimeout:       fotoMonitorTimeout,
		WriteTimeout:      fotoMonitorTimeout,
		MaxHeaderBytes:    16 << 10,
	}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	c.log.Infof("fotos: recebendo do aparelho na porta %d", porta)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		c.log.Errorf("fotos: receptor parou: %v", err)
	}
}

// monitorHandler atende o Monitor do aparelho. `access_photo` entra na fila;
// `dao` (access_logs novos) acorda a coleta na hora; o resto só recebe 200.
func (c *Collector) monitorHandler(fila chan<- fotoPendente) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !c.doAparelho(r.RemoteAddr) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusOK)
			return
		}
		caminho := strings.TrimSuffix(r.URL.Path, "/")
		switch {
		case strings.HasSuffix(caminho, "/access_photo"):
			body, err := io.ReadAll(io.LimitReader(r.Body, fotoMaxBody+1))
			if err != nil || len(body) > fotoMaxBody {
				http.Error(w, "foto grande demais", http.StatusRequestEntityTooLarge)
				return
			}
			if p, ok := c.montarFoto(body); ok {
				select {
				case fila <- p:
				default:
					c.log.Errorf("fotos: fila cheia, foto do usuário %s descartada", p.userID)
				}
			}
		case strings.HasSuffix(caminho, "/dao"):
			// batida nova no aparelho: busca já, sem esperar o pollSeconds
			c.CollectNow()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})
}

// doAparelho: só o próprio aparelho (ou a máquina local, p/ teste) fala com o receptor.
func (c *Collector) doAparelho(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	if dev := net.ParseIP(strings.TrimSpace(c.cfg.DeviceIp)); dev != nil {
		return dev.Equal(ip)
	}
	// DeviceIp é um nome: resolve uma vez por pedido (raro; rede local).
	addrs, err := net.LookupIP(strings.TrimSpace(c.cfg.DeviceIp))
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if a.Equal(ip) {
			return true
		}
	}
	return false
}

// montarFoto lê o corpo do aparelho (valores vêm como string ou número) e monta
// o JSON para o Thera, com a matrícula traduzida do user_id.
func (c *Collector) montarFoto(body []byte) (fotoPendente, bool) {
	var in map[string]any
	if err := json.Unmarshal(body, &in); err != nil {
		c.log.Errorf("fotos: corpo inválido do aparelho: %v", err)
		return fotoPendente{}, false
	}
	txt := func(k string) string {
		switch v := in[k].(type) {
		case string:
			return strings.TrimSpace(v)
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64)
		case json.Number:
			return v.String()
		}
		return ""
	}
	foto := txt("access_photo")
	userID := txt("user_id")
	when := txt("time")
	if foto == "" || when == "" || userID == "" || userID == "0" {
		return fotoPendente{}, false // sem foto ou sem pessoa identificada: nada a ligar
	}
	deviceID := txt("device_id")
	if deviceID == "" || deviceID == "0" {
		if id := c.cfg.DeviceIdInt(); id != 0 {
			deviceID = itoa(id)
		}
	}
	out := map[string]string{
		"device_id":     deviceID,
		"time":          when,
		"user_id":       userID,
		"event":         txt("event"),
		"portal_id":     txt("portal_id"),
		"identifier_id": txt("identifier_id"),
		"access_photo":  foto,
	}
	if reg := c.registrationFor(userID); reg != "" {
		out["registration"] = reg
	}
	buf, err := json.Marshal(out)
	if err != nil {
		return fotoPendente{}, false
	}
	return fotoPendente{body: buf, userID: userID, eventAt: when}, true
}

// enviarFotos repassa as fotos ao Thera, uma por vez, com poucas tentativas.
func (c *Collector) enviarFotos(ctx context.Context, fila <-chan fotoPendente) {
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-fila:
			var err error
			for tent := 0; tent < fotoTentativas; tent++ {
				if tent > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Duration(tent*tent) * 3 * time.Second):
					}
				}
				if err = c.thera.PostAccessPhoto(ctx, p.body); err == nil {
					break
				}
			}
			if err != nil {
				c.log.Errorf("fotos: não enviei a foto do usuário %s (%s): %v", p.userID, p.eventAt, err)
			} else {
				c.fotosEnviadas.Add(1)
			}
		}
	}
}

// FotosEnviadas é quantas fotos de batida foram repassadas ao Thera desde o início.
func (c *Collector) FotosEnviadas() int64 { return c.fotosEnviadas.Load() }
