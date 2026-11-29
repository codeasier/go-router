package singlepilot

import "testing"

// Generic Chat must not claim the native MiniMax Code CN namespace before
// (or after) its Messages serving path is enabled.
func TestGenericMiniMaxCodeNamespace(t *testing.T) {
	for _, tc := range []struct {
		id       string
		reserved bool
	}{
		{"minimax-code", true},
		{"MiniMax-Code", true},
		{"minimax-code-custom", false},
		{"openai-compatible-demo", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			conn, err := GenericConfigured(tc.id, []string{"fixture-model"}, "https://upstream.invalid/v1", "fixture-key", nil)
			if tc.reserved {
				if err == nil || err.Error() != "reserved provider ID" {
					t.Fatalf("expected reserved namespace rejection, got %v", err)
				}
				return
			}
			if err != nil || conn.id != tc.id {
				t.Fatalf("generic namespace not preserved: %v", err)
			}
		})
	}
}
