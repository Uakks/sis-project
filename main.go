package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Uakks/sis-project/internal/analyzer"
	"github.com/Uakks/sis-project/internal/httpapi"
	"github.com/Uakks/sis-project/internal/service"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "HTTP listen address")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *addr); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, addr string) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()

	tasks := service.NewService(analyzer.PasswordAnalyzer{})
	if err := tasks.Start(2, 10); err != nil {
		return fmt.Errorf("start workers: %w", err)
	}
	server := &http.Server{
		Handler:           httpapi.New(tasks),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	log.Printf("listening on http://%s", listener.Addr())

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-serveDone:
	}
	shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := shutdown(shutdownContext, server, tasks)
	if serveErr == nil {
		serveErr = <-serveDone
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(serveErr, shutdownErr)
}

func shutdown(ctx context.Context, server *http.Server, tasks *service.Service) error {
	tasks.BeginShutdown()
	httpErr := server.Shutdown(ctx)
	if httpErr != nil {
		httpErr = fmt.Errorf("HTTP shutdown: %w", errors.Join(httpErr, server.Close()))
	}
	workerErr := tasks.Shutdown(ctx)
	if workerErr != nil {
		workerErr = fmt.Errorf("worker shutdown: %w", workerErr)
	}
	return errors.Join(httpErr, workerErr)
}
