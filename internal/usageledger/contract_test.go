package usageledger

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The testdata pages are shared byte for byte with the T3 Code side of wire contract v1.
func TestContractPagesRoundTrip(t *testing.T) {
	for _, name := range []string{"contract_v1_page.json", "contract_v1_has_more.json"} {
		t.Run(name, func(t *testing.T) {
			fixture, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Fatal(err)
			}
			decoder := json.NewDecoder(bytes.NewReader(fixture))
			decoder.DisallowUnknownFields()
			var page Page
			if err = decoder.Decode(&page); err != nil {
				t.Fatalf("decode: %v", err)
			}
			encoded, err := json.MarshalIndent(page, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(append(encoded, '\n'), fixture) {
				t.Fatalf("round trip differs:\n%s", encoded)
			}
		})
	}
}

func TestContractPageKeysAlwaysPresent(t *testing.T) {
	encoded, err := json.Marshal(Page{Requests: []Row{{}}})
	if err != nil {
		t.Fatal(err)
	}
	var generic struct {
		Requests []map[string]json.RawMessage `json:"requests"`
	}
	if err = json.Unmarshal(encoded, &generic); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"seq", "request_id", "tag", "started_at", "finished_at", "provider", "model", "response_model",
		"response_id", "service_tier", "response_service_tier", "agent_id", "parent_agent_id",
		"failed", "status_code", "tokens",
	} {
		if _, ok := generic.Requests[0][key]; !ok {
			t.Errorf("row key %q missing", key)
		}
	}
	if string(generic.Requests[0]["response_id"]) != "null" {
		t.Errorf("empty response_id = %s, want null", generic.Requests[0]["response_id"])
	}
}
