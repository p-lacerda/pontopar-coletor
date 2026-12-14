//go:build windows

package collector

import (
	"fmt"
	"os/exec"
	"strconv"
	"syscall"
)

const regraFirewall = "TheraMais Coletor - fotos do relogio"

// abrirFirewall libera a porta do receptor de fotos para a rede local, uma vez.
// O serviço roda como LocalSystem, que pode criar a regra. Sem janela de console.
func abrirFirewall(porta int, log Logger) {
	semJanela := &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	ver := exec.Command("netsh", "advfirewall", "firewall", "show", "rule", "name="+regraFirewall)
	ver.SysProcAttr = semJanela
	if ver.Run() == nil {
		return // já existe
	}
	add := exec.Command("netsh", "advfirewall", "firewall", "add", "rule",
		"name="+regraFirewall, "dir=in", "action=allow", "protocol=TCP",
		"localport="+strconv.Itoa(porta), "profile=any", "remoteip=localsubnet")
	add.SysProcAttr = semJanela
	if out, err := add.CombinedOutput(); err != nil {
		log.Errorf("fotos: não consegui liberar a porta %d no firewall do Windows: %v %s", porta, err, fmt.Sprint(string(out)))
		return
	}
	log.Infof("fotos: porta %d liberada no firewall do Windows (rede local)", porta)
}
