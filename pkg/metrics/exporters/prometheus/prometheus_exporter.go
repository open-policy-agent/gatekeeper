package prometheus

import (
	"context"
	"flag"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/metrics/exporters/common"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/sdk/metric"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	Name              = "prometheus"
	namespace         = "gatekeeper"
	readHeaderTimeout = 60 * time.Second
)

var (
	log                   = logf.Log.WithName("prometheus-exporter")
	prometheusBindAddress = flag.String("prometheus-bind-address", "", "Host address for the Prometheus metrics endpoint (empty listens on all interfaces)")
	prometheusPort        = flag.Int("prometheus-port", 8888, "Prometheus port for metrics backend")
)

func Start(ctx context.Context) error {
	var err error
	e, err := prometheus.New(
		prometheus.WithNamespace(namespace),
		prometheus.WithoutScopeInfo(),
	)
	if err != nil {
		common.AddReader(nil)
		return err
	}
	reader := metric.WithReader(e)
	common.AddReader(reader)

	server := newPromSrv(*prometheusBindAddress, *prometheusPort)
	errCh := make(chan error)
	srv := func() {
		err := server.ListenAndServe()
		errCh <- err
	}
	go srv()
	select {
	case <-ctx.Done():
		log.Info("shutting down prometheus server")
		if err := server.Shutdown(ctx); err != nil {
			return err
		}
	case err := <-errCh:
		if err != nil {
			return err
		}
	}
	return nil
}

func newPromSrv(host string, port int) *http.Server {
	sm := http.NewServeMux()
	sm.Handle("/metrics", promhttp.Handler())
	server := &http.Server{
		Addr:              net.JoinHostPort(host, strconv.Itoa(port)),
		Handler:           sm,
		ReadHeaderTimeout: readHeaderTimeout,
	}
	return server
}
