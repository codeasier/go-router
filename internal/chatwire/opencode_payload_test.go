package chatwire

import (
	"fmt"
	"testing"
)

func TestOpenCodeGoResponseHasUnambiguousEnvelope(t *testing.T) {
	for _, route := range []struct{ kind, payload string }{
		{"chat.completion", `{"message":{"role":"assistant","content":"ok"}}`},
		{"chat.completion.chunk", `{"delta":{"content":"ok"}}`},
	} {
		t.Run(route.kind, func(t *testing.T) {
			choices := fmt.Sprintf(`"choices":[%s]`, route.payload)
			object := fmt.Sprintf(`"object":%q`, route.kind)
			for _, fields := range []string{object + "," + choices, choices, `"object":"",` + choices} {
				if _, ok := ParsePayloadWithDefaultObject([]byte("{"+fields+"}"), route.kind); !ok {
					t.Errorf("one canonical envelope, or optional omitted discriminator, should be accepted: %s", fields)
				}
			}
			for _, fields := range []string{
				`"object":"other",` + object + "," + choices,
				object + "," + object + "," + choices,
				fmt.Sprintf(`%s,"OBJECT":%q,%s`, object, route.kind, choices),
				fmt.Sprintf(`"OBJECT":%q,%s`, route.kind, choices),
				object + `,"CHOICES":[],` + choices,
				object + `,"choices":[],` + choices,
			} {
				if _, ok := ParsePayloadWithDefaultObject([]byte("{"+fields+"}"), route.kind); ok {
					t.Errorf("noncanonical or ambiguous envelope accepted: %s", fields)
				}
			}
		})
	}
}
