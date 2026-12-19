// sandbox-api is the lab's sandbox control plane (Docker runtime; records in Postgres from L2).
//
//	go run ./cmd/sandbox-api            # listens on localhost:8080
//	go run ./cmd/sandbox-api -runtime docker-cli   # option A: shell out to the docker program
//	go run ./cmd/sandbox-api -db postgres://localhost:5432/sandboxlab?sslmode=disable
//	curl -X POST -H 'Idempotency-Key: k1' localhost:8080/sandboxes
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"

	"github.com/RitikaxG/sandbox-lab/internal/api"
	"github.com/RitikaxG/sandbox-lab/internal/runtime"
	"github.com/RitikaxG/sandbox-lab/internal/store"
)

func main() {
	addr := flag.String("addr", "localhost:8080", "address to listen on")
	which := flag.String("runtime", "docker", "docker (Engine SDK, decision 001) or docker-cli (option A, for the flip)")
	dsn := flag.String("db", envOr("SANDBOX_LAB_DB", "postgres://localhost:5432/sandboxlab?sslmode=disable"),
		"Postgres connection string (or set SANDBOX_LAB_DB)")
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds) // L1 break 2 times the API's reaction to the millisecond

	var rt runtime.Runtime
	var err error
	switch *which {
	case "docker":
		rt, err = runtime.NewDocker()
	case "docker-cli":
		rt, err = runtime.NewDockerCLI()
	default:
		log.Fatalf("unknown -runtime %q", *which)
	}
	if err != nil {
		log.Fatalf("%s: %v", *which, err)
	}
	ctx := context.Background()
	db, err := store.Open(ctx, *dsn)
	if err != nil {
		log.Fatalf("postgres: %v", err)
	}
	srv := api.New(rt, db)
	// L2: before taking requests, finish or fix every create the last run left pending.
	if err := srv.Repair(ctx); err != nil {
		log.Fatalf("repair: %v", err)
	}
	log.Printf("sandbox-api (%s) listening on %s", *which, *addr)
	log.Fatal(http.ListenAndServe(*addr, srv.Routes()))
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
