package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/6igtree/opensubledger"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/client"
)

func main() {
	url := os.Getenv("OPENSUBLEDGER_DATABASE_URL")
	if url == "" {
		log.Fatal("set OPENSUBLEDGER_DATABASE_URL")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	c, err := client.Dial(client.Options{HostPort: os.Getenv("TEMPORAL_ADDRESS")})
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()
	if err := opensubledger.RunWorker(ctx, c, db); err != nil {
		log.Fatal(err)
	}
}
