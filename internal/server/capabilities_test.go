package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The status document advertises the node's capability inventory; an apply
// receipt stays the four fields an operator compares field for field.
func TestManagementStatusReportsCapabilities(t *testing.T) {
	key := "management-read-key-0123456789abcdef0123"
	management, err := NewManagementWithOptions(ManagementOptions{
		Addr:         "127.0.0.1:20129",
		NodeID:       "node-a",
		Key:          key,
		Capabilities: []string{"listener:inference", "lifecycle:drain", "security:ingress-auth"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/admin/v1/status", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	management.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var status struct {
		NodeID       string   `json:"node_id"`
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatalf("unreadable status %q: %v", w.Body.String(), err)
	}
	if status.NodeID != "node-a" || len(status.Capabilities) != 3 || status.Capabilities[2] != "security:ingress-auth" {
		t.Fatalf("status = %+v", status)
	}

	receipt := makeNodeStatus("node-a", ConfigIdentity{Ready: true, Revision: "r1", Digest: "d1"})
	if receipt.Capabilities != nil {
		t.Fatalf("an apply receipt carried an inventory: %+v", receipt)
	}
}
