package main

import (
	"concurrentgo/internal/hostlimits"
	"concurrentgo/internal/server"
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "local listen address (do not expose without authentication)")
	flag.Parse()
	log.Printf("runtime: logical_cpus=%d GOMAXPROCS=%d", runtime.NumCPU(), runtime.GOMAXPROCS(0))
	limits := hostlimits.Read()
	log.Printf("FD preflight: soft=%d hard=%d kernel_per_process=%d reserve=%d recommended_concurrency=%d", limits.FDSoft, limits.FDHard, limits.FDKernelPerProcess, limits.FDReserve, limits.RecommendedConcurrency)
	if limits.Warning != "" {
		log.Printf("FD note: %s", limits.Warning)
	}
	app := server.New(server.Config{
		ProxyAPIURL:       os.Getenv("PROXY_API_URL"),
		ProxySettingsPath: os.Getenv("PROXYFLOW_SETTINGS_PATH"),
		DeviceRoot:        os.Getenv("VERIFIER_DEVICE_ROOT"),
	})
	// Account files are streamed into the on-disk queue and may legitimately
	// take much longer than an ordinary API request. Keep the header deadline
	// for slowloris protection, while handlers enforce their own body limits.
	srv := &http.Server{Addr: *addr, Handler: app.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	stop, done := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer done()
	errs := make(chan error, 1)
	go func() { errs <- srv.Serve(listener) }()
	log.Printf("ProxyFlow console: http://%s (proxy test + optional device registration/account verification; credentials are not logged)", listener.Addr())
	select {
	case <-stop.Done():
	case err = <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Printf("serve error: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := app.Shutdown(ctx); err != nil {
		log.Printf("task shutdown: %v", err)
	}
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
		log.Printf("HTTP shutdown: %v", err)
	}
}
