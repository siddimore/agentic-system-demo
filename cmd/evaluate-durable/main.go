package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type packet struct {
	ID        string            `json:"id"`
	Documents map[string]string `json:"documents"`
}

type finding struct {
	Status  string   `json:"status"`
	Reason  string   `json:"reason"`
	Sources []string `json:"sources"`
}

type result struct {
	Finding  finding           `json:"finding"`
	Evidence map[string]string `json:"evidence"`
}

type brief struct {
	Draft    result `json:"draft"`
	Verified result `json:"verified"`
}

type storedCase struct {
	ID        string          `json:"id"`
	Version   int             `json:"version"`
	Status    string          `json:"status"`
	BriefHash string          `json:"brief_hash"`
	Brief     json.RawMessage `json:"brief"`
	Decision  *decision       `json:"decision"`
	Error     string          `json:"error"`
}

type decision struct {
	Action string `json:"action"`
}

type workflowFixture struct {
	InitialPacket    string `json:"initial_packet"`
	InitialExpected  string `json:"initial_expected"`
	InitialAction    string `json:"initial_action"`
	RevisionPacket   string `json:"revision_packet"`
	RevisionExpected string `json:"revision_expected"`
	FinalAction      string `json:"final_action"`
}

type evaluator struct {
	baseURL  string
	client   *http.Client
	fixtures string
}

func main() {
	baseURL := flag.String("url", "http://localhost:8080", "durable API base URL")
	fixtures := flag.String("fixtures", "fixtures", "directory containing JSON fixtures")
	flag.Parse()

	e := evaluator{
		baseURL:  strings.TrimRight(*baseURL, "/"),
		client:   &http.Client{Timeout: 10 * time.Second},
		fixtures: *fixtures,
	}
	if err := e.evaluate(); err != nil {
		fmt.Fprintln(os.Stderr, "evaluation failed:", err)
		os.Exit(1)
	}
}

func (e evaluator) evaluate() error {
	status, health, err := e.request(http.MethodGet, "/healthz", nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("durable API health check: HTTP %d: %s", status, health)
	}

	labels, err := e.loadJSON(filepath.Join(e.fixtures, "labels.json"))
	if err != nil {
		return err
	}
	var expected map[string]string
	if err := json.Unmarshal(labels, &expected); err != nil {
		return fmt.Errorf("decode fixture labels: %w", err)
	}
	runID := fmt.Sprintf("durable-eval-%d", time.Now().UnixNano())
	matches := 0
	caseNames := make([]string, 0, len(expected))
	for name := range expected {
		caseNames = append(caseNames, name)
	}
	sort.Strings(caseNames)
	for _, name := range caseNames {
		want := expected[name]
		caseID := runID + "-" + name
		input, err := e.loadPacket(name, caseID)
		if err != nil {
			return err
		}
		if _, err := e.submit(caseID, input); err != nil {
			return err
		}
		current, err := e.waitForReview(caseID, 1)
		if err != nil {
			return err
		}
		got, err := checkFinding(current, want)
		if err != nil {
			return err
		}
		if _, err := e.decide(caseID, current.BriefHash, "approve"); err != nil {
			return err
		}
		approved, err := e.getCase(caseID)
		if err != nil {
			return err
		}
		if approved.Status != "approved" || approved.Decision == nil || approved.Decision.Action != "approve" {
			return fmt.Errorf("%s: approval was not persisted", caseID)
		}
		matches++
		fmt.Printf("%-10s verified=%-9s expected=%-9s decision=approved\n", name, got.Status, want)
	}

	if err := e.evaluateRevisionCycle(runID); err != nil {
		return err
	}
	fmt.Printf("Verified labels %d/%d | durable human-review cycle passed\n", matches, len(expected))
	if matches != len(expected) {
		return fmt.Errorf("only %d of %d expected labels matched", matches, len(expected))
	}
	return nil
}

func (e evaluator) evaluateRevisionCycle(runID string) error {
	raw, err := e.loadJSON(filepath.Join(e.fixtures, "durable-workflow.json"))
	if err != nil {
		return err
	}
	var scenario workflowFixture
	if err := json.Unmarshal(raw, &scenario); err != nil {
		return fmt.Errorf("decode durable workflow fixture: %w", err)
	}
	caseID := runID + "-revision"
	initialPacket, err := e.loadPacket(scenario.InitialPacket, caseID)
	if err != nil {
		return err
	}
	if _, err := e.submit(caseID, initialPacket); err != nil {
		return err
	}
	initial, err := e.waitForReview(caseID, 1)
	if err != nil {
		return err
	}
	initialFinding, err := checkFinding(initial, scenario.InitialExpected)
	if err != nil {
		return err
	}

	status, body, err := e.request(http.MethodPost, "/v1/cases/"+caseID+"/decision", map[string]string{
		"brief_hash": strings.Repeat("0", 64),
		"reviewer":   "durable-evaluator",
		"action":     scenario.InitialAction,
	})
	if err != nil {
		return err
	}
	if status != http.StatusConflict {
		return fmt.Errorf("%s: stale brief hash should return HTTP 409, got %d: %s", caseID, status, body)
	}
	if _, err := e.decide(caseID, initial.BriefHash, scenario.InitialAction); err != nil {
		return err
	}

	revisionPacket, err := e.loadPacket(scenario.RevisionPacket, caseID)
	if err != nil {
		return err
	}
	status, body, err = e.request(http.MethodPut, "/v1/cases/"+caseID+"/revision", revisionPacket)
	if err != nil {
		return err
	}
	if status != http.StatusAccepted {
		return fmt.Errorf("%s: revision was not queued: HTTP %d: %s", caseID, status, body)
	}
	var revisedQueued storedCase
	if err := json.Unmarshal(body, &revisedQueued); err != nil {
		return fmt.Errorf("decode queued revision: %w", err)
	}
	if revisedQueued.Version != 2 {
		return fmt.Errorf("%s: expected revision version 2, got %d", caseID, revisedQueued.Version)
	}

	revised, err := e.waitForReview(caseID, 2)
	if err != nil {
		return err
	}
	revisedFinding, err := checkFinding(revised, scenario.RevisionExpected)
	if err != nil {
		return err
	}
	if _, err := e.decide(caseID, revised.BriefHash, scenario.FinalAction); err != nil {
		return err
	}
	final, err := e.getCase(caseID)
	if err != nil {
		return err
	}
	if final.Status != "approved" || final.Decision == nil || final.Decision.Action != "approve" {
		return fmt.Errorf("%s: final approval was not persisted", caseID)
	}
	fmt.Printf("revision   v1=%s -> revise -> v2=%s -> %s\n",
		initialFinding.Status, revisedFinding.Status, scenario.FinalAction)
	return nil
}

func (e evaluator) submit(caseID string, input packet) (storedCase, error) {
	status, body, err := e.request(http.MethodPost, "/v1/cases", input)
	if err != nil {
		return storedCase{}, err
	}
	if status != http.StatusAccepted {
		return storedCase{}, fmt.Errorf("submit case %s: HTTP %d: %s", caseID, status, body)
	}
	var created storedCase
	if err := json.Unmarshal(body, &created); err != nil {
		return storedCase{}, fmt.Errorf("decode created case: %w", err)
	}
	return created, nil
}

func (e evaluator) getCase(caseID string) (storedCase, error) {
	status, body, err := e.request(http.MethodGet, "/v1/cases/"+caseID, nil)
	if err != nil {
		return storedCase{}, err
	}
	if status != http.StatusOK {
		return storedCase{}, fmt.Errorf("read case %s: HTTP %d: %s", caseID, status, body)
	}
	var current storedCase
	if err := json.Unmarshal(body, &current); err != nil {
		return storedCase{}, fmt.Errorf("decode case: %w", err)
	}
	return current, nil
}

func (e evaluator) waitForReview(caseID string, version int) (storedCase, error) {
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		current, err := e.getCase(caseID)
		if err != nil {
			return storedCase{}, err
		}
		if current.Version == version && (current.Status == "awaiting_review" || current.Status == "failed") {
			if current.Status == "failed" {
				return storedCase{}, fmt.Errorf("case %s failed: %s", caseID, current.Error)
			}
			return current, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return storedCase{}, fmt.Errorf("timed out waiting for case %s version %d", caseID, version)
}

func (e evaluator) decide(caseID, briefHash, action string) (decision, error) {
	status, body, err := e.request(http.MethodPost, "/v1/cases/"+caseID+"/decision", map[string]string{
		"brief_hash": briefHash,
		"reviewer":   "durable-evaluator",
		"action":     action,
	})
	if err != nil {
		return decision{}, err
	}
	if status != http.StatusCreated {
		return decision{}, fmt.Errorf("decision for %s: HTTP %d: %s", caseID, status, body)
	}
	var saved decision
	if err := json.Unmarshal(body, &saved); err != nil {
		return decision{}, fmt.Errorf("decode decision: %w", err)
	}
	return saved, nil
}

func (e evaluator) loadPacket(name, caseID string) (packet, error) {
	raw, err := e.loadJSON(filepath.Join(e.fixtures, name+".json"))
	if err != nil {
		return packet{}, err
	}
	var input packet
	if err := json.Unmarshal(raw, &input); err != nil {
		return packet{}, fmt.Errorf("decode packet fixture %s: %w", name, err)
	}
	input.ID = caseID
	return input, nil
}

func (e evaluator) loadJSON(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read fixture %s: %w", path, err)
	}
	return raw, nil
}

func checkFinding(current storedCase, expected string) (finding, error) {
	var briefResult brief
	if err := json.Unmarshal(current.Brief, &briefResult); err != nil {
		return finding{}, fmt.Errorf("%s: decode brief: %w", current.ID, err)
	}
	got := briefResult.Verified.Finding
	if got.Status != expected {
		return finding{}, fmt.Errorf("%s: expected verified=%s, got %+v", current.ID, expected, got)
	}
	for _, source := range got.Sources {
		if briefResult.Verified.Evidence[source] == "" {
			return finding{}, fmt.Errorf("%s: citation %q is not in retrieved evidence", current.ID, source)
		}
	}
	if len(current.BriefHash) != 64 {
		return finding{}, fmt.Errorf("%s: missing or invalid brief hash", current.ID)
	}
	return got, nil
}

func (e evaluator) request(method, path string, body any) (int, []byte, error) {
	var requestBody io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("encode request: %w", err)
		}
		requestBody = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, e.baseURL+path, requestBody)
	if err != nil {
		return 0, nil, fmt.Errorf("create API request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := e.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("call durable API %s: %w", path, err)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil {
		return response.StatusCode, nil, fmt.Errorf("read API response: %w", err)
	}
	if len(responseBody) > 1<<20 {
		return response.StatusCode, nil, errors.New("API response exceeds 1 MiB")
	}
	return response.StatusCode, responseBody, nil
}
