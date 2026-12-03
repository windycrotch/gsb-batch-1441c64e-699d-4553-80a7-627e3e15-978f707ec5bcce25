package internal

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	order "github.com/rasadov/EcommerceAPI/order/client"
	"github.com/rasadov/EcommerceAPI/payment/proto/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
)

// StartServers runs the Kafka consumer, gRPC server and HTTP webhook server
// concurrently. When ctx is cancelled the consumer stops pulling and finishes
// or hands back in-flight messages; the RPC servers are stopped gracefully.
func StartServers(
	ctx context.Context,
	service Service,
	consumer *EventConsumer,
	orderURL string,
	grpcPort, webhookPort int,
) error {
	var wg sync.WaitGroup
	errCh := make(chan error, 3)

	// Start the product-events consumer when a message source was configured.
	if consumer != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := consumer.Start(ctx); err != nil {
				errCh <- fmt.Errorf("kafka consumer error: %w", err)
			}
		}()
	}

	grpcServer := grpc.NewServer()
	webhookSrv := buildWebhookServer(service, orderURL)

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := listenGRPCWithServer(grpcServer, service, orderURL, grpcPort); err != nil {
			errCh <- fmt.Errorf("gRPC server error: %w", err)
		}
	}()

	webhookHTTPServer := &http.Server{
		Addr:    fmt.Sprintf(":%d", webhookPort),
		Handler: webhookSrv.routes(),
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		log.Printf("Webhook server listening on port %d", webhookPort)
		if err := webhookHTTPServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("webhook server error: %w", err)
		}
	}()

	// Stop the RPC servers once the shutdown signal arrives, while the consumer
	// drains independently under the same context.
	go func() {
		<-ctx.Done()
		grpcServer.GracefulStop()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := webhookHTTPServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("Webhook server shutdown error: %v", err)
		}
	}()

	go func() {
		wg.Wait()
		close(errCh)
	}()

	return <-errCh
}

const shutdownTimeout = 10 * time.Second

// webhookBundle keeps the webhook dependencies together for StartServers.
type webhookBundle struct {
	service     Service
	orderClient *order.Client
}

func buildWebhookServer(service Service, orderURL string) *webhookBundle {
	orderClient, err := order.NewClient(orderURL)
	if err != nil {
		log.Printf("Warning: failed to create order client for webhook: %v", err)
	}
	return &webhookBundle{service: service, orderClient: orderClient}
}

func (b *webhookBundle) routes() http.Handler {
	mux := http.NewServeMux()
	server := &WebhookServer{service: b.service, orderClient: b.orderClient}
	mux.HandleFunc("/webhook/payment", server.HandlePaymentWebhook)
	return mux
}

func listenGRPCWithServer(serv *grpc.Server, service Service, orderURL string, port int) error {
	orderClient, err := order.NewClient(orderURL)
	if err != nil {
		return err
	}

	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		orderClient.Close()
		return err
	}

	pb.RegisterPaymentServiceServer(serv, &grpcServer{
		pb.UnimplementedPaymentServiceServer{},
		service,
		orderClient,
	})
	reflection.Register(serv)

	return serv.Serve(lis)
}

// ListenGRPC preserves the standalone entry point used outside the combined
// server lifecycle.
func ListenGRPC(service Service, orderURL string, port int) error {
	orderClient, err := order.NewClient(orderURL)
	if err != nil {
		return err
	}

	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		orderClient.Close()
		return err
	}

	serv := grpc.NewServer()
	pb.RegisterPaymentServiceServer(serv, &grpcServer{
		pb.UnimplementedPaymentServiceServer{},
		service,
		orderClient,
	})
	reflection.Register(serv)

	return serv.Serve(lis)
}

// listenWebhook is retained for callers that only run the HTTP endpoint.
func listenWebhook(service Service, orderURL string, port int) error {
	orderClient, err := order.NewClient(orderURL)
	if err != nil {
		return err
	}
	defer orderClient.Close()

	webhookServer := &WebhookServer{
		service:     service,
		orderClient: orderClient,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/webhook/payment", webhookServer.HandlePaymentWebhook)

	server := &http.Server{
		Addr:    fmt.Sprintf(":%d", port),
		Handler: mux,
	}

	log.Printf("Webhook server listening on port %d", port)
	return server.ListenAndServe()
}
