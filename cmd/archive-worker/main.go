package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dial, err := loadArchiveDial()
	if err != nil {
		log.Fatalf("archive protocol: %v", err)
	}
	log.Printf("archive protocol worker starting")
	if err := runProtocol(ctx, dial); err != nil {
		log.Fatalf("archive protocol: %v", err)
	}
}

func loadArchiveDial() (protocolDial, error) {
	if err := refuseLegacyStores(); err != nil {
		return protocolDial{}, err
	}
	return loadProtocolDial()
}

func refuseLegacyStores() error {
	if os.Getenv("DATABASE_URL") != "" || os.Getenv("REDIS_ADDR") != "" {
		return errors.New("DATABASE_URL and REDIS_ADDR are not used")
	}
	return nil
}
