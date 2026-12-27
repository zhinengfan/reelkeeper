package panel

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
)

func TestContainerPanelAcceptsOnlyDeclaredHostPeer(t *testing.T) {
	const origin = "http://127.0.0.1:7571"
	valid := Options{Addr: "0.0.0.0:7571", Origin: origin, HostGateway: netip.MustParseAddr("172.30.0.1")}
	if err := validateNetwork(&valid); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*Options){
		func(o *Options) { o.Origin = "http://192.168.10.1:7571" },
		func(o *Options) { o.Origin = "http://localhost:7571" },
		func(o *Options) { o.Origin = "" },
		func(o *Options) { o.HostGateway = netip.MustParseAddr("192.0.2.10") },
		func(o *Options) { o.TLSConfig = &tls.Config{} },
		func(o *Options) { o.TrustedProxy = netip.MustParseAddr("172.30.0.1") },
		func(o *Options) { o.Addr = "192.168.1.12:7571" },
	} {
		bad := valid
		edit(&bad)
		if validateNetwork(&bad) == nil {
			t.Fatalf("accepted network: %+v", bad)
		}
	}
	app := &Service{opts: valid}
	public, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		peer, host, extra string
		want              bool
	}{
		{"172.30.0.1:1234", public.Host, "", true},
		{"172.30.0.2:1234", public.Host, "", false},
		{"127.0.0.1:1234", public.Host, "", false},
		{"172.30.0.1:1234", "other.invalid:7571", "", false},
		{"172.30.0.1:1234", public.Host, "Forwarded", false},
		{"172.30.0.1:1234", public.Host, "X-Forwarded-For", false},
		{"172.30.0.1:1234", public.Host, "X-Forwarded-Port", false},
	} {
		req := httptest.NewRequest(http.MethodPost, origin+"/api/pair", nil)
		req.RemoteAddr, req.Host = tc.peer, tc.host
		req.Header.Set("Origin", origin)
		if tc.extra != "" {
			req.Header.Set(tc.extra, "test")
		}
		if app.allowed(public, req) != tc.want {
			t.Errorf("wrong gateway policy for %+v", tc)
		}
	}
}
