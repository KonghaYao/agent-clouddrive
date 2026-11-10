package main

import (
	"context"
	"github.com/agentclouddrive/agent-clouddrive/internal/bootstrap"
	"github.com/agentclouddrive/agent-clouddrive/internal/transport"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	svc, browser, closeFn, e := bootstrap.OpenAPI(ctx)
	if e != nil {
		log.Fatal("startup dependency/configuration check failed; check configured services and secret files")
	}
	defer closeFn()
	if (len(svc.Config.MasterKeys) > 0 || svc.Config.ExternalWriteEnabled) && (!svc.Config.AllowUnverifiedOCIS || !svc.Config.DelegationVerified) {
		log.Print("WARN external identities are enabled but DRIVE_OCIS_INTEGRATION_VERIFIED and DRIVE_DELEGATION_VERIFIED are not both true; download, version, move and external write flows will fail closed")
	}
	api := &transport.API{Service: svc, BFF: browser}
	mcp := &http.Server{Addr: svc.Config.MCPListen, Handler: api.MCPHandler(), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 90 * time.Second}
	go func() {
		if e := mcp.ListenAndServe(); e != nil && e != http.ErrServerClosed {
			log.Print("MCP listener failed")
			stop()
		}
	}()
	h := api.Server()
	go func() {
		if e := h.Run(); e != nil {
			log.Print("REST listener failed")
			stop()
		}
	}()
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = mcp.Shutdown(shutdown)
	_ = h.Shutdown(shutdown)
}
