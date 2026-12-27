package main

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/zhinengfan/reelkeeper/internal/panel"
)

type panelFlags struct {
	addr, origin, proxy, gateway, cert, key string
}

func (p *panelFlags) bind(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.StringVar(&p.addr, "panel-addr", "", "Setup listener address when opened (RK_PANEL_ADDR, default "+panel.DefaultAddr+")")
	flags.StringVar(&p.origin, "panel-origin", "", "Exact public setup origin (RK_PANEL_ORIGIN)")
	flags.StringVar(&p.proxy, "panel-trusted-proxy", "", "IP of the single trusted HTTPS proxy (RK_PANEL_TRUSTED_PROXY)")
	flags.StringVar(&p.gateway, "panel-host-gateway", "", "Private IPv4 host peer or docker for a loopback-only host mapping (RK_PANEL_HOST_GATEWAY)")
	flags.StringVar(&p.cert, "panel-cert", "", "PEM certificate chain for direct HTTPS (RK_PANEL_CERT)")
	flags.StringVar(&p.key, "panel-key", "", "PEM key for direct HTTPS (RK_PANEL_KEY)")
}

func panelValue(flag, name string) string {
	if flag != "" {
		return strings.TrimSpace(flag)
	}
	return strings.TrimSpace(os.Getenv("RK_PANEL_" + name))
}

func (p panelFlags) options(dir string) (panel.Options, error) {
	opts := panel.Options{DataDir: dir, Assets: panel.Assets(), Addr: panelValue(p.addr, "ADDR"), Origin: panelValue(p.origin, "ORIGIN")}
	if raw := panelValue(p.proxy, "TRUSTED_PROXY"); raw != "" {
		ip, err := netip.ParseAddr(raw)
		if err != nil || ip.Zone() != "" {
			return opts, errors.New("panel proxy must be one IP address")
		}
		opts.TrustedProxy = ip
	}
	if raw := panelValue(p.gateway, "HOST_GATEWAY"); raw != "" {
		var err error
		if raw == "docker" {
			f, openErr := os.Open("/proc/net/route")
			if openErr != nil {
				return opts, errors.New("cannot read container routes for the panel")
			}
			defer f.Close()
			opts.HostGateway, err = dockerGateway(f)
		} else {
			opts.HostGateway, err = netip.ParseAddr(raw)
		}
		if err != nil {
			return opts, errors.New("set one private IPv4 address for the Docker host gateway")
		}
	}
	cert, key := panelValue(p.cert, "CERT"), panelValue(p.key, "KEY")
	if cert != "" || key != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return opts, errors.New("cannot load the setup TLS certificate and key")
		}
		opts.TLSConfig = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	}
	return opts, nil
}

func dockerGateway(routes io.Reader) (netip.Addr, error) {
	var gateway netip.Addr
	invalid := errors.New("no single private default gateway")
	lines := bufio.NewScanner(routes)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 8 || fields[1] != "00000000" || fields[7] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil || flags&3 != 3 {
			continue
		}
		n, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil || len(fields[2]) != 8 || gateway.IsValid() {
			return netip.Addr{}, invalid
		}
		// Linux exposes the IPv4 gateway as a little-endian hex word on the supported Docker architectures.
		gateway = netip.AddrFrom4([4]byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)})
	}
	if lines.Err() != nil || !gateway.IsPrivate() {
		return netip.Addr{}, invalid
	}
	return gateway, nil
}

func startPanel(c *saveController) (*panel.Service, error) {
	opts, err := c.opts.panel.options(resolveDataDir(c.global))
	if err != nil {
		return nil, err
	}
	app, err := newSetupApplication(c)
	if err != nil {
		return nil, errors.New("cannot read the managed documents")
	}
	return panel.Start(opts, app, app)
}
