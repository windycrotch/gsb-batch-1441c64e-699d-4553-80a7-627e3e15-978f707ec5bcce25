package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/kernelshard/expose/internal/server"
)

// newServerCmd creates the 'expose server' command.
// it starts a self-hosted expose server.
func newServerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run a self-hosted expose server",
		Long: `Start a self-hosted tunnel server on your VPS.
				
		Clients can connect using:
			expose tunnel --server=yourdomain.com --provider=selfhosted
		
		Example:
			expose server --domain=tunnel.mysite.com --control-port=7890 --public-port=8080`,
		RunE: runServerCmd,
	}

	cmd.Flags().IntP("control-port", "c", 7890, "Port for client connections")
	cmd.Flags().IntP("public-port", "p", 8080, "Port for public HTTP traffic")
	cmd.Flags().StringP("domain", "d", "localhost", "Domain for public URLs")
	cmd.Flags().StringP("token", "t", "", "Auth token to protect the server (or EXPOSE_SERVER_TOKEN env)")
	cmd.Flags().Duration("retention", 0, "How long a subdomain is retained after its control connection disconnects before being released (or EXPOSE_SERVER_RETENTION env, e.g. 30s)")
	return cmd
}

// runServerCmd runs the  self-hosted tunnel server.
func runServerCmd(cmd *cobra.Command, _ []string) error {
	domain, _ := cmd.Flags().GetString("domain")
	controlPort, _ := cmd.Flags().GetInt("control-port")
	publicPort, _ := cmd.Flags().GetInt("public-port")
	token, _ := cmd.Flags().GetString("token")
	if token == "" {
		token = os.Getenv("EXPOSE_SERVER_TOKEN")
	}

	srv := server.NewServer(domain, controlPort, publicPort).WithToken(token)

	// Retention window: explicit flag wins, otherwise the env var, otherwise
	// the server's built-in default. Invalid values fall back to the default.
	retention, _ := cmd.Flags().GetDuration("retention")
	if retention == 0 {
		if raw := strings.TrimSpace(os.Getenv("EXPOSE_SERVER_RETENTION")); raw != "" {
			if parsed, err := time.ParseDuration(raw); err == nil {
				retention = parsed
			} else {
				fmt.Printf("Ignoring invalid EXPOSE_SERVER_RETENTION %q: %v\n", raw, err)
			}
		}
	}
	srv.WithRetentionPeriod(retention)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigChan
		fmt.Println("\nShutting down server...")
		cancel()
	}()

	fmt.Printf("🚀 Expose server starting...\n")
	return srv.Start(ctx)
}
