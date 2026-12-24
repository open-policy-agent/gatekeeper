package prometheus

import "testing"

func TestPrometheusServerAddress(t *testing.T) {
	for _, tc := range []struct {
		name string
		host string
		port int
		want string
	}{
		{"default", *prometheusBindAddress, *prometheusPort, ":8888"},
		{"port only", "", 9000, ":9000"},
		{"IPv4 loopback", "127.0.0.1", 9000, "127.0.0.1:9000"},
		{"IPv6 loopback", "::1", 8888, "[::1]:8888"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := newPromSrv(tc.host, tc.port).Addr; got != tc.want {
				t.Errorf("server address = %q, want %q", got, tc.want)
			}
		})
	}
}
