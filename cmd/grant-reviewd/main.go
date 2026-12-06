package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cloudwego/eino/components/model"
	"grant-review-agent/internal/review"
	"grant-review-agent/internal/workflow"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run(args []string) error {
	mode := "api"
	if len(args) > 1 {
		return fmt.Errorf("usage: grant-reviewd [api|worker]")
	}
	if len(args) == 1 {
		mode = args[0]
	}
	if mode != "api" && mode != "worker" {
		return fmt.Errorf("unknown mode %q; use api or worker", mode)
	}

	databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if databaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, err := workflow.Open(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer store.Close()

	if mode == "api" {
		address := os.Getenv("LISTEN_ADDR")
		if address == "" {
			address = ":8080"
		}
		server := &http.Server{
			Addr:              address,
			Handler:           workflow.NewAPI(store),
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		serverErr := make(chan error, 1)
		go func() {
			log.Printf("API listening on %s", address)
			serverErr <- server.ListenAndServe()
		}()
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdownCtx); err != nil {
				return fmt.Errorf("shutdown API: %w", err)
			}
			return nil
		case err := <-serverErr:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return fmt.Errorf("serve API: %w", err)
		}
	}

	chatModel, modelName, err := configuredModel(ctx)
	if err != nil {
		return err
	}
	log.Printf("worker started with model %s", modelName)
	err = workflow.NewWorker(store, chatModel, modelName, log.Default()).Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func configuredModel(ctx context.Context) (model.ToolCallingChatModel, string, error) {
	modelName := os.Getenv("MODEL")
	if modelName == "" {
		modelName = "scripted"
	}
	if modelName == "scripted" {
		return review.Scripted{}, modelName, nil
	}
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" {
		return nil, "", fmt.Errorf("set OPENAI_API_KEY to run live model %q", modelName)
	}
	chatModel, err := review.NewOpenAI(ctx, &http.Client{Timeout: 25 * time.Second}, apiKey, modelName)
	if err != nil {
		return nil, "", fmt.Errorf("configure model: %w", err)
	}
	return chatModel, modelName, nil
}
