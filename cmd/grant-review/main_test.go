package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestDraftAndDecision(t *testing.T) {
	dir := t.TempDir()
	args := []string{"draft", "-input", "../../fixtures/disputed.json", "-dir", dir}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.brief.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("brief files: %v, %v", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var brief Brief
	if err := json.Unmarshal(raw, &brief); err != nil {
		t.Fatal(err)
	}
	if brief.Draft.Finding.Status != "supported" || brief.Verified.Finding.Status != "uncertain" {
		t.Fatalf("unexpected findings: %+v", brief)
	}
	decisionArgs := []string{"decide", "-brief", files[0], "-reviewer", "demo", "-action", "approve", "-sha256"}
	if err := run(append(decisionArgs, "stale")); err == nil {
		t.Fatal("accepted stale hash")
	}
	if err := run(append(decisionArgs, hash(raw))); err != nil {
		t.Fatal(err)
	}
	if err := run(append(decisionArgs, hash(raw))); err == nil {
		t.Fatal("accepted second decision")
	}
}
