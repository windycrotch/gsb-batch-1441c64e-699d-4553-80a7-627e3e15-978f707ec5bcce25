package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/rasadov/EcommerceAPI/payment/config"
	"github.com/rasadov/EcommerceAPI/payment/internal"
	"github.com/rasadov/EcommerceAPI/pkg/kafka"
	"github.com/rasadov/EcommerceAPI/pkg/kafka/stream"
	"github.com/tinrab/retry"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// consumerGroupID is the group whose committed offsets let the consumer resume
// from the last acknowledged message after a restart.
const consumerGroupID = "payment-product-events"

func main() {
	// SIGINT/SIGTERM cancel this context, which stops the consumer from pulling
	// new messages and drains or hands back in-flight work before exit.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var db *gorm.DB
	retry.ForeverSleep(2*time.Second, func(_ int) (err error) {
		db, err = gorm.Open(postgres.Open(config.DatabaseURL), &gorm.Config{})
		if err != nil {
			log.Println(err)
		}
		return
	})

	repository, err := internal.NewPostgresRepository(db)
	if err != nil {
		log.Fatalf("failed to initialise payment repository: %v", err)
	}

	dodoClient := internal.NewDodoClient(config.DodoAPIKEY, config.DodoTestMode)
	service := internal.NewPaymentService(dodoClient, repository)

	var eventConsumer *internal.EventConsumer
	if config.KafkaBrokers != "" {
		// The durable event ledger is the idempotency and dead-letter store. It
		// shares the database handle with the payment repository.
		ledger, err := internal.NewEventLedger(db)
		if err != nil {
			log.Fatalf("failed to initialise event ledger: %v", err)
		}

		var source stream.MessageSource
		retry.ForeverSleep(2*time.Second, func(_ int) error {
			src, err := kafka.NewSaramaMessageSource(
				[]string{config.KafkaBrokers},
				consumerGroupID,
				kafka.DefaultSaramaConfig(),
			)
			if err != nil {
				log.Printf("Failed to create Kafka message source: %v", err)
				return err
			}
			source = src
			return nil
		})

		productSync := internal.NewProductSyncAdapter(service, repository)
		eventConsumer = internal.NewEventConsumer(source, ledger, productSync, config.ProductEventsTopic)
	} else {
		log.Println("Kafka brokers not configured; product event consumer is disabled")
	}

	log.Fatal(internal.StartServers(ctx, service, eventConsumer, config.OrderServiceURL, config.GrpcPort, config.WebhookPort))
}
