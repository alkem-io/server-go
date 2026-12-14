package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/migrations"
)

func main() {
	database := flag.String("database", "", "database connection URL")
	timeout := flag.Duration("timeout", 0, "initialization deadline")
	fingerprints := flag.Bool("fingerprints", false, "print the embedded migration fingerprints in version order")
	flag.Parse()
	if *fingerprints {
		stamps, err := migrations.Fingerprints()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(strings.Join(stamps, "\n"))
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, config.DB{URL: *database, TransactionTimeout: *timeout})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, database config.DB) error {
	if database.URL == "" {
		return fmt.Errorf("database connection URL is required")
	}
	settings, err := database.PoolConfig()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, database.TransactionTimeout)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	if err != nil {
		return err
	}
	defer pool.Close()
	return migrations.Up(ctx, pool)
}
