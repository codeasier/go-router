package grokcliwire

import (
	"bytes"
	"encoding/json"
	"io"
	"unicode/utf8"
)

// SpendingLimit distinguishes the recognized Grok CLI HTTP 402 signal for an
// operator. Never echo arbitrary upstream code/message or decide on a retry.
// Unknown/malformed 402s remain ordinary payment-required responses.
func SpendingLimit(status int, body []byte) bool {
	if status != 402 || len(body) > MaxFrame || !utf8.Valid(body) || !validEscapes(body) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	v, err := readValue(dec, 0)
	if err != nil {
		return false
	}
	if _, err = dec.Token(); err != io.EOF {
		return false
	}
	return str(fields(v)["code"]) == "personal-team-blocked:spending-limit"
}
