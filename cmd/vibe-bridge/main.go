// Command vibe-bridge serves OpenAI-style text chat through the official Vibe ACP agent.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
)

func main() {
	if err := run(); err != nil {
		log.Error(err)
		os.Exit(1)
	}
}

func run() error {
	port := flag.Int("port", 8789, "Loopback port for the OpenAI API")
	executable := flag.String("vibe-acp", "vibe-acp", "Path to the official Vibe ACP executable")
	model := flag.String("vibe-model", "", "Vibe model alias to select, or the Vibe profile's active model when unset")
	exposedModel := flag.String("model-id", defaultModelID, "OpenAI model ID exposed by the bridge")
	maxConcurrency := flag.Int("max-concurrency", 2, "Maximum number of concurrent Vibe ACP requests")
	flag.Parse()

	if *maxConcurrency < 1 {
		return errors.New("-max-concurrency must be at least 1")
	}
	modelName := strings.TrimSpace(*exposedModel)
	if modelName == "" {
		return errors.New("-model-id must not be empty")
	}
	token, present := os.LookupEnv("VIBE_BRIDGE_TOKEN")
	if !present || strings.TrimSpace(token) == "" || strings.ContainsAny(token, " \t\r\n") {
		return errors.New("set VIBE_BRIDGE_TOKEN to a private bearer token without whitespace")
	}
	binary, err := exec.LookPath(*executable)
	if err != nil {
		return fmt.Errorf("find the official vibe-acp executable: %w", err)
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return fmt.Errorf("resolve the Vibe ACP executable path: %w", err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(*port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for Vibe bridge requests: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	agent := &vibeAgent{binary: binary, model: strings.TrimSpace(*model)}
	handler := &openAIHandler{
		token:   token,
		modelID: modelName,
		agent:   agent,
		slots:   make(chan struct{}, *maxConcurrency),
	}
	server := &http.Server{
		Handler: handler.routes(),
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}
	log.WithFields(log.Fields{
		"address":         listener.Addr().String(),
		"model_id":        modelName,
		"max_concurrency": *maxConcurrency,
	}).Info("Vibe bridge listening")
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case errServe := <-served:
		if !errors.Is(errServe, http.ErrServerClosed) {
			return fmt.Errorf("serve Vibe bridge: %w", errServe)
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if errShutdown := server.Shutdown(shutdown); errShutdown != nil {
			if errClose := server.Close(); errClose != nil {
				log.WithError(errClose).Error("close Vibe bridge HTTP server after shutdown failure")
			}
			return fmt.Errorf("stop Vibe bridge: %w", errShutdown)
		}
	}
	return nil
}
