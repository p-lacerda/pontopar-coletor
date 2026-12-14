//go:build !windows

package collector

// abrirFirewall só tem efeito no Windows (onde o coletor roda nos clientes).
func abrirFirewall(int, Logger) {}
