package grokcliwire

import "testing"

func TestSpendingLimit(t *testing.T) {
	for _, v := range []struct {
		status int
		body   string
		want   bool
	}{
		{402, `{"code":"personal-team-blocked:spending-limit","error":"synthetic fixture"}`, true},
		{403, `{"code":"personal-team-blocked:spending-limit"}`, false},
		{402, `{"code":"something-else","message":"personal-team-blocked:spending-limit"}`, false},
		{402, `{"code":"not-this","code":"personal-team-blocked:spending-limit"}`, false},
		{402, `[]`, false}, {402, "", false},
	} {
		if got := SpendingLimit(v.status, []byte(v.body)); got != v.want {
			t.Fatalf("status %d: %v", v.status, got)
		}
	}
}
