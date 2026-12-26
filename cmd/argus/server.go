package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/argusxdr/argus/internal/httpx"
)

var serverCmd = &cobra.Command{
	Use:   "server",
	Short: "Manage Argus server (start, stop, status, logs)",
	Long:  `Start, stop, check status, or view logs for the Argus server.`,
}

// server start: start the Argus server
var serverStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the Argus server",
	Long: `Start the server with the API and the dashboard. This is the same as argus api without
flags: the settings come from the environment and argus.yaml. It runs in the foreground
until it is told to stop. To keep it running, use Docker Compose or a service manager;
there are examples in the folder deployments.`,
	Args: cobra.NoArgs,
}

// configuredURL returns where the server of this computer is, going by the settings
// that both have. Flags of the server are not known here.
func configuredURL() string {
	bindFlags(apiCmd, apiFlags) // for the default
	return httpx.LocalURL(viper.GetString("server.http.addr"))
}

// serverURL is configuredURL, unless cmd has the flag --http-port.
func serverURL(cmd *cobra.Command) string {
	if port, _ := cmd.Flags().GetString("http-port"); port != "" {
		return "http://localhost:" + port
	}
	return configuredURL()
}

// server stop: stop the Argus server
var serverStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the Argus server",
	Long:  `Stop the running Argus server process.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		address := serverURL(cmd)

		// Try to find PID by checking health endpoint
		healthURL := address + "/health"
		resp, err := http.Get(healthURL)
		if err != nil {
			return fmt.Errorf("server not responding at %s", healthURL)
		}
		resp.Body.Close()

		// Try to gracefully shutdown
		shutdownURL := address + "/shutdown"
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		req, _ := http.NewRequestWithContext(ctx, "POST", shutdownURL, nil)
		client := &http.Client{Timeout: 10 * time.Second}
		resp, err = client.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("the server at %s is still running: it cannot be stopped over HTTP. "+
				"Stop its process or container", address)
		}

		fmt.Println("Server stop signal sent")
		return nil
	},
}

// server status: check if server is running
var serverStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Check if the Argus server is running",
	Long: `Check whether the Argus server on this computer answers, at the address it is
configured to listen on (server.http.addr). Fails if it does not.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		address := serverURL(cmd)
		healthURL := address + "/health"
		client := &http.Client{Timeout: 5 * time.Second}

		resp, err := client.Get(healthURL)
		if err != nil {
			fmt.Printf("Server status: DOWN (unreachable at %s)\n", healthURL)
			return err
		}
		defer resp.Body.Close()

		if resp.StatusCode == 200 {
			fmt.Println("Server status: UP")
			fmt.Printf("  HTTP: %s\n", address)
			return nil
		}

		return fmt.Errorf("the server at %s answered with status %d", healthURL, resp.StatusCode)
	},
}

// server logs: view server logs
var serverLogsCmd = &cobra.Command{
	Use:   "logs",
	Short: "View server logs",
	Long:  `Display logs from the running Argus server. Requires 'tail' command.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		follow, _ := cmd.Flags().GetBool("follow")
		lines, _ := cmd.Flags().GetInt("lines")

		logFile := "/var/log/argus/argus.log"
		if _, err := os.Stat(logFile); err != nil {
			// Try docker-compose logs
			dataDir, _ := cmd.Flags().GetString("data-dir")
			if dataDir == "" {
				dataDir = ".argus"
			}

			fmt.Printf("Attempting to fetch logs from docker-compose...\n")
			tailArgs := []string{"compose", "logs"}
			if follow {
				tailArgs = append(tailArgs, "-f")
			}
			tailArgs = append(tailArgs, "--tail="+fmt.Sprintf("%d", lines))

			dockerCmd := exec.Command("docker", tailArgs...)
			dockerCmd.Dir = dataDir
			dockerCmd.Stdout = os.Stdout
			dockerCmd.Stderr = os.Stderr
			return dockerCmd.Run()
		}

		// Use tail to follow logs
		tailArgs := []string{fmt.Sprintf("-%d", lines)}
		if follow {
			tailArgs = append(tailArgs, "-f")
		}
		tailArgs = append(tailArgs, logFile)

		tailCmd := exec.Command("tail", tailArgs...)
		tailCmd.Stdout = os.Stdout
		tailCmd.Stderr = os.Stderr
		return tailCmd.Run()
	},
}

func init() {
	rootCmd.AddCommand(serverCmd)

	serverStartCmd.RunE = runAPI
	serverCmd.AddCommand(serverStartCmd)

	serverCmd.AddCommand(serverStopCmd)
	serverStopCmd.Flags().String("http-port", "", "HTTP port, if not the configured one")

	serverCmd.AddCommand(serverStatusCmd)
	serverStatusCmd.Flags().String("http-port", "", "HTTP port, if not the configured one")

	serverCmd.AddCommand(serverLogsCmd)
	serverLogsCmd.Flags().BoolP("follow", "f", false, "Follow logs (like tail -f)")
	serverLogsCmd.Flags().IntP("lines", "n", 50, "Number of lines to display")
	serverLogsCmd.Flags().String("data-dir", ".argus", "Data directory for docker-compose")
}
