// Command dce-driver is the DCE driver: the DBOS engine, the Job executor, the DagRun
// controller and the HTTP API, in one process. Its settings are DCE_* environment variables
// (package config).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/sajonaro/distr-comp-eng/internal/config"
	"github.com/sajonaro/distr-comp-eng/internal/engine"
	"github.com/sajonaro/distr-comp-eng/internal/kube"
	"github.com/sajonaro/distr-comp-eng/internal/server"
)

const shutdownTimeout = 10 * time.Second

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("driver stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s, err := config.FromOS()
	if err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	k, err := kube.Connect()
	if err != nil {
		return fmt.Errorf("kubernetes: %w", err)
	}
	// DBOS gets a context of its own: cancelling a workflow's context cancels the workflow
	// durably, and a stopping driver must leave its runs to the next one. Shutdown stops it.
	dbosCtx, err := dbos.NewContext(context.Background(), dbos.Config{
		AppName: "dce-driver", DatabaseURL: s.DBURL, ApplicationVersion: engine.WorkflowVersion, Logger: log,
	})
	if err != nil {
		return fmt.Errorf("dbos: %w", err)
	}
	defer dbos.Shutdown(dbosCtx, shutdownTimeout) // last: after the API and the controller

	dagRuns := kube.NewDagRuns(k.Dynamic, k.Core, s.Namespace)
	eng := engine.New(dbosCtx, kube.NewJobExecutor(k.Core, dagRuns, s, log),
		engine.Limits{MaxPods: s.MaxPods, MaxGPUPods: s.MaxGPUPods}, log)
	if err := eng.Launch(); err != nil { // recovers the workflows the last driver left in flight
		return fmt.Errorf("launch: %w", err)
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { kube.NewController(eng, dagRuns, s, log).Run(ctx) })

	api := &http.Server{Addr: s.Listen, Handler: server.New(eng, dagRuns, s), ReadHeaderTimeout: 10 * time.Second}
	shutdown := make(chan error, 1)
	go func() {
		<-ctx.Done()
		drain, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		shutdown <- api.Shutdown(drain)
	}()
	log.Info("driver up", "listen", s.Listen, "namespace", s.Namespace, "version", engine.WorkflowVersion)
	if err := api.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		stop()
		return err
	}
	return <-shutdown // in-flight requests are done
}
