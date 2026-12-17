package webui

import (
	_ "embed"
	"strings"
)

// dashboardHTML é a página única do painel (V1). Os marcadores {{TOKEN}} e {{VERSION}}
// são substituídos pelo servidor a cada GET /.
//
//go:embed dashboard.html
var dashboardHTML string

// dashboardV2Template é o layout da V2 Beta (GET /v2). Só o layout e o CSS são
// dela: o script, os ícones e as telas de Refill/Configurações/Registros vêm da
// V1 e são encaixados nos marcadores <!--V1:*--> por composeV2 — assim toda
// correção feita na V1 vale também na V2.
//
//go:embed dashboard_v2.html
var dashboardV2Template string

var dashboardV2HTML = composeV2(dashboardHTML, dashboardV2Template)

// v2Fallback é servido se a V1 mudar a ponto de os marcadores não baterem: em
// vez de derrubar o serviço, a V2 manda o usuário de volta para a V1.
const v2Fallback = `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=/"><title>PontoPar</title>`

func composeV2(v1, tpl string) string {
	// O Git no Windows pode entregar o HTML embutido com finais CRLF.
	v1 = strings.ReplaceAll(v1, "\r\n", "\n")
	symbols, ok1 := cutV1(v1, `<svg width="0" height="0" style="position:absolute" aria-hidden="true">`, "</svg>", true)
	views, ok2 := cutV1(v1, "<!-- ================= REFILL ================= -->", "  </main>", false)
	tail, ok3 := cutV1(v1, `<div class="savebar" id="savebar">`, "<script>\n'use strict';", false)
	script, ok4 := cutV1(v1, "<script>\n'use strict';", "</script>", true)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return v2Fallback
	}
	return strings.NewReplacer(
		"<!--V1:SYMBOLS-->", symbols,
		"<!--V1:VIEWS-->", views,
		"<!--V1:TAIL-->", tail,
		"<!--V1:SCRIPT-->", script,
	).Replace(tpl)
}

// cutV1 devolve o trecho de s que começa em start e vai até end (incluindo end
// se includeEnd).
func cutV1(s, start, end string, includeEnd bool) (string, bool) {
	i := strings.Index(s, start)
	if i < 0 {
		return "", false
	}
	j := strings.Index(s[i:], end)
	if j < 0 {
		return "", false
	}
	j += i
	if includeEnd {
		j += len(end)
	}
	return s[i:j], true
}
