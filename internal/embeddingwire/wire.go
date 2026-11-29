// Package embeddingwire projects bounded JSON for a resolved custom embeddings
// node. It never selects a provider, reads credentials, or opens a connection.
package embeddingwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/codeasier/go-router/internal/chatwire"
)

const (
	MaxRequest  = 256 << 10
	MaxResponse = 1 << 20
)

var (
	ErrBody       = errors.New("invalid embeddings JSON body")
	ErrLimit      = errors.New("embeddings body exceeds byte limit")
	ErrModel      = errors.New("missing or invalid resolved embedding model")
	ErrInput      = errors.New("embedding input must be a nonempty string or an array")
	ErrDimensions = errors.New("invalid embedding dimensions")
)

// ProjectRequest replaces the client-facing model with the already resolved
// upstream model. The caller must bind it to its selected connection.
// Only embedding fields are projected: custom nodes have no declared input_type.
func ProjectRequest(resolvedModel string, r io.Reader) ([]byte, error) {
	if resolvedModel == "" || !utf8.ValidString(resolvedModel) {
		return nil, ErrModel
	}
	if len(resolvedModel) > MaxRequest {
		return nil, ErrLimit
	}
	b, err := boundedObject(r, MaxRequest)
	if err != nil {
		return nil, err
	}
	f, ok := members(b, "model", "input", "encoding_format", "dimensions")
	if !ok {
		return nil, ErrBody
	}
	in := f["input"]
	if len(in) == 0 || (in[0] != '[' && (in[0] != '"' || bytes.Equal(in, []byte(`""`)))) {
		return nil, ErrInput
	}
	enc := f["encoding_format"]
	if !truthy(enc) {
		enc = json.RawMessage(`"float"`)
	}
	dim, err := dimensions(f["dimensions"])
	if err != nil {
		return nil, err
	}
	projected := struct {
		Model      string          `json:"model"`
		Input      json.RawMessage `json:"input"`
		Encoding   json.RawMessage `json:"encoding_format"`
		Dimensions float64         `json:"dimensions,omitempty"`
	}{resolvedModel, in, enc, dim}
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(projected); err != nil {
		return nil, ErrBody
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	if len(body) > MaxRequest {
		return nil, ErrLimit
	}
	return body, nil
}

func truthy(v []byte) bool {
	if len(v) == 0 {
		return false
	}
	switch v[0] {
	case 'n', 'f':
		return false
	case '"':
		return !bytes.Equal(v, []byte(`""`))
	case 't', '{', '[':
		return true
	default:
		n, _ := strconv.ParseFloat(string(v), 64)
		return n != 0
	}
}

var decimal = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[Ee][+-]?[0-9]+)?$`)

// jsNumberString handles the decimal and unsigned base-prefixed string forms
// accepted by Number(). Bound integer conversion before doing any bigint work.
func jsNumberString(s string) float64 {
	s = strings.TrimFunc(s, func(r rune) bool {
		return unicode.Is(unicode.Zs, r) || strings.ContainsRune("\t\n\v\f\r\u2028\u2029\uFEFF", r)
	})
	if len(s) > 2 && s[0] == '0' {
		base, bits := 0, 0
		switch s[1] {
		case 'x', 'X':
			base, bits = 16, 4
		case 'o', 'O':
			base, bits = 8, 3
		case 'b', 'B':
			base, bits = 2, 1
		}
		if base != 0 {
			digits := strings.TrimLeft(s[2:], "0")
			if len(digits) == 0 || len(digits) > (1024+bits-1)/bits {
				return 0
			}
			i, ok := new(big.Int).SetString(digits, base)
			if !ok || i.Sign() <= 0 || (digits[0] == '+' || digits[0] == '-') {
				return 0
			}
			n, _ := i.Float64()
			return n
		}
	}
	if !decimal.MatchString(s) {
		return 0
	}
	n, _ := strconv.ParseFloat(s, 64)
	return n
}

func dimensions(v []byte) (float64, error) {
	if len(v) == 0 {
		return 0, nil
	}
	var n float64
	switch v[0] {
	case 'f', 'n':
		return 0, nil
	case 't':
		n = 1
	case '[', '{':
		// Number(array) uses its comma-joined text. Only a singleton
		// chain can yield a positive number, so never build that string.
		var compound any
		d := json.NewDecoder(bytes.NewReader(v))
		d.UseNumber()
		if d.Decode(&compound) != nil {
			return 0, ErrDimensions
		}
		value, err := compoundDimension(compound)
		if err != nil {
			return 0, err
		}
		n = value
	case '"':
		var s string
		if json.Unmarshal(v, &s) != nil {
			return 0, ErrDimensions
		}
		n = jsNumberString(s)
	default:
		n, _ = strconv.ParseFloat(string(v), 64)
	}
	if n <= 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, nil
	}
	return n, nil
}

// compoundDimension visits only array elements: a plain object's own fields
// do not take part in conversion. Shadowing toString with a JSON value leaves
// no callable conversion to a primitive and the reference rejects the build.
func compoundDimension(x any) (float64, error) {
	switch a := x.(type) {
	case map[string]any:
		if _, shadowed := a["toString"]; shadowed {
			return 0, ErrDimensions
		}
	case []any:
		var n float64
		for _, item := range a {
			v, err := compoundDimension(item)
			if err != nil {
				return 0, err
			}
			n = v
		}
		if len(a) == 1 {
			return n, nil
		}
	case string:
		return jsNumberString(a), nil
	case json.Number:
		n, _ := strconv.ParseFloat(a.String(), 64)
		return n, nil
	}
	return 0, nil // text for booleans, nulls, and nonsingleton arrays is not positive numeric
}

// Response keeps the original valid success object intact. Usage is separate
// accounting evidence: nil means unknown, not a zero-token observation.
type Response struct {
	Body  []byte
	Usage *chatwire.Usage
}

// ReadResponse reads a success object from the custom adapter; the caller owns
// HTTP status classification and closing/cancelling the response stream.
func ReadResponse(r io.Reader) (Response, error) {
	b, err := boundedObject(r, MaxResponse)
	if err != nil {
		return Response{}, err
	}
	result := Response{Body: b}
	if f, unambiguous := members(b, "usage"); unambiguous {
		result.Usage = exactUsage(f["usage"])
	}
	return result, nil
}

func boundedObject(r io.Reader, limit int64) ([]byte, error) {
	if r == nil {
		return nil, ErrBody
	}
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(b)) > limit {
		return nil, ErrLimit
	}
	if err != nil {
		return nil, ErrBody
	}
	trim := bytes.TrimSpace(b)
	if len(trim) == 0 || trim[0] != '{' || !utf8.Valid(b) || !json.Valid(b) {
		return nil, ErrBody
	}
	return b, nil
}

// Exact, case-sensitive JS property names; duplicate observed fields must not
// influence dispatch or accounting. Extension fields are never interpreted.
func members(b []byte, names ...string) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(b))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return nil, false
	}
	m := make(map[string]json.RawMessage, len(names))
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, false
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, false
		}
		for _, n := range names {
			if key == n {
				if _, exists := m[n]; exists {
					return nil, false
				}
				m[n] = v
				break
			}
		}
	}
	return m, true // callers supply already validated JSON
}

func present(v []byte) bool { return len(v) != 0 && !bytes.Equal(v, []byte("null")) }
func coalesce(a, b []byte) []byte {
	if present(a) {
		return a
	}
	return b
}
func safeInt(b []byte) (int64, bool) {
	if !present(b) || (b[0] != '-' && (b[0] < '0' || b[0] > '9')) {
		return 0, false
	}
	n, _ := strconv.ParseFloat(string(b), 64)
	if math.IsInf(n, 0) || math.Trunc(n) != n || math.Abs(n) > 9007199254740991 {
		return 0, false
	}
	return int64(n), true
}

func exactUsage(raw []byte) *chatwire.Usage {
	f, ok := members(raw, "estimated", "prompt_tokens", "input_tokens", "completion_tokens", "output_tokens", "total_tokens")
	if !ok || bytes.Equal(f["estimated"], []byte("true")) {
		return nil
	}
	p, ok := safeInt(coalesce(f["prompt_tokens"], f["input_tokens"]))
	if !ok || p <= 0 {
		return nil
	}
	if c := coalesce(f["completion_tokens"], f["output_tokens"]); present(c) {
		if n, ok := safeInt(c); !ok || n != 0 {
			return nil
		}
	}
	total, ok := safeInt(f["total_tokens"])
	if !ok || total != p {
		return nil
	}
	return &chatwire.Usage{PromptTokens: p, CompletionTokens: 0, TotalTokens: total}
}
