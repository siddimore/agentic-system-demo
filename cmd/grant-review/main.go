package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/model"
	"grant-review-agent/internal/review"
)

type Brief struct {
	CaseID    string        `json:"case_id"`
	Policy    string        `json:"policy"`
	Model     string        `json:"model"`
	InputHash string        `json:"input_hash"`
	Draft     review.Result `json:"draft"`
	Verified  review.Result `json:"verified"`
}

type Decision struct {
	DraftHash string    `json:"draft_hash"`
	Reviewer  string    `json:"reviewer"`
	Action    string    `json:"action"`
	Time      time.Time `json:"time"`
}

func hash(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: grant-review draft|decide [flags]")
	}
	switch args[0] {
	case "draft":
		flags := flag.NewFlagSet("draft", flag.ContinueOnError)
		input := flags.String("input", "", "synthetic packet JSON")
		dir := flags.String("dir", "runs", "local artifact directory")
		modelName := flags.String("model", "scripted", "scripted or an OpenAI model ID")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		raw, err := readBounded(*input)
		if err != nil {
			return err
		}
		var packet review.Packet
		if err := json.Unmarshal(raw, &packet); err != nil {
			return err
		}
		if strings.TrimSpace(packet.ID) == "" {
			return fmt.Errorf("packet requires an ID")
		}
		ctx := context.Background()
		var chatModel model.ToolCallingChatModel = review.Scripted{}
		if *modelName != "scripted" {
			key := os.Getenv("OPENAI_API_KEY")
			if key == "" {
				return fmt.Errorf("set OPENAI_API_KEY to run a live model")
			}
			chatModel, err = review.NewOpenAI(ctx, &http.Client{Timeout: 25 * time.Second}, key, *modelName)
			if err != nil {
				return err
			}
		}
		draft, err := review.Run(ctx, chatModel, packet, nil)
		if err != nil {
			return fmt.Errorf("draft: %w", err)
		}
		verified, err := review.Run(ctx, chatModel, packet, &draft.Finding)
		if err != nil {
			return fmt.Errorf("independent check: %w", err)
		}
		brief := Brief{CaseID: packet.ID, Policy: review.Policy, Model: *modelName, InputHash: hash(raw), Draft: draft, Verified: verified}
		data, err := encode(brief)
		if err != nil {
			return err
		}
		id := hash(data)
		path := filepath.Join(*dir, id+".brief.json")
		if err := writeNew(path, data); err != nil {
			if !os.IsExist(err) {
				return err
			}
			existing, readErr := readBounded(path)
			if readErr != nil || hash(existing) != id {
				return fmt.Errorf("existing brief failed integrity check: %s", path)
			}
		}
		fmt.Printf("%s\nDraft SHA-256: %s\n", path, id)
		return nil
	case "decide":
		flags := flag.NewFlagSet("decide", flag.ContinueOnError)
		path := flags.String("brief", "", "path to the reviewed brief")
		expected := flags.String("sha256", "", "hash displayed when the brief was generated")
		reviewer := flags.String("reviewer", "", "local reviewer label")
		action := flags.String("action", "", "approve or revise")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if strings.TrimSpace(*reviewer) == "" || (*action != "approve" && *action != "revise") {
			return fmt.Errorf("provide -reviewer and -action approve|revise")
		}
		raw, err := readBounded(*path)
		if err != nil {
			return err
		}
		id := hash(raw)
		if id != *expected || filepath.Base(*path) != id+".brief.json" {
			return fmt.Errorf("brief does not match the expected hash")
		}
		var brief Brief
		if err := json.Unmarshal(raw, &brief); err != nil {
			return err
		}
		if brief.CaseID == "" || brief.Policy != review.Policy {
			return fmt.Errorf("invalid brief")
		}
		data, err := encode(Decision{DraftHash: id, Reviewer: *reviewer, Action: *action, Time: time.Now().UTC()})
		if err != nil {
			return err
		}
		output := filepath.Join(filepath.Dir(*path), id+".decision.json")
		if err := writeNew(output, data); err != nil {
			if os.IsExist(err) {
				return fmt.Errorf("a decision already exists for this brief")
			}
			return err
		}
		fmt.Println(output)
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func readBounded(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return data, nil
}

func encode(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	return append(data, '\n'), err
}

// Publish a complete file without overwriting a concurrent decision.
func writeNew(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(data)
	if writeErr == nil {
		writeErr = temp.Sync()
	}
	closeErr := temp.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Link(temp.Name(), path)
}
