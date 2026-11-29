package antigravityimage

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"strings"
)

const (
	maxReferences          = 4
	maxReferenceBytes      = 96 << 10
	maxReferenceTotalBytes = 192 << 10
	maxReferenceSide       = 1024
	maxReferencePixels     = 2 << 20 // Across all reference images.
	// Maximal total base64, small framing/escaping slack, and the old text limit.
	maxReferenceRequest = maxReferenceTotalBytes*4/3 + maxRequest + 8<<10
	referencePrefix     = "data:image/png;base64,"
)

type outboundPart struct {
	Inline *inlinePNG `json:"inlineData,omitempty"`
	Text   string     `json:"text,omitempty"`
}
type inlinePNG struct {
	Data string `json:"data"`
	MIME string `json:"mimeType"`
}

// Use the pinned adapter's field precedence and flattening order. Every
// input must match the allowed local shape; never silently drop a bad item.
func referenceParts(m object) ([]outboundPart, error) {
	var parts []outboundPart
	var totalBytes, totalPixels int
	for _, key := range [...]string{"reference_images", "images", "reference_image", "image"} {
		raw := m[key]
		if len(raw) == 0 {
			continue
		}
		items := []json.RawMessage{raw}
		if raw[0] == '[' {
			var e error
			items, e = each(raw, maxReferences-len(parts))
			if e != nil || len(items) == 0 {
				return nil, malformed
			}
		}
		for _, item := range items {
			if len(parts) >= maxReferences {
				return nil, malformed
			}
			if len(item) != 0 && item[0] == '{' {
				obj, e := members(item)
				if e != nil || len(obj) != 1 || obj["b64_json"] == nil {
					return nil, malformed
				}
				item = obj["b64_json"]
			}
			data, ok := str(item)
			if !ok {
				return nil, malformed
			}
			if strings.HasPrefix(data, referencePrefix) {
				data = strings.TrimPrefix(data, referencePrefix)
			} else if len(data) <= 100 {
				// Raw base64 only, with the reference adapter's minimum shape.
				return nil, malformed
			}
			if len(data) == 0 || len(data) > base64.StdEncoding.EncodedLen(maxReferenceBytes) || strings.ContainsAny(data, "\r\n") {
				return nil, malformed
			}
			decoded, pixels, e := checkedPNG(data, maxReferenceSide, maxReferencePixels-totalPixels)
			if e != nil || len(decoded) > maxReferenceBytes || totalBytes+len(decoded) > maxReferenceTotalBytes {
				return nil, malformed
			}
			totalPixels += pixels
			totalBytes += len(decoded)
			parts = append(parts, outboundPart{Inline: &inlinePNG{Data: data, MIME: "image/png"}})
		}
	}
	return parts, nil
}

// The caller first bounds encoded length and disallows line breaks. Inspect
// geometry before decompression, then validate the full PNG including IEND.
func checkedPNG(s string, side, pixelBudget int) ([]byte, int, error) {
	b, e := base64.StdEncoding.Strict().DecodeString(s)
	if e != nil {
		return nil, 0, malformed
	}
	cfg, e := png.DecodeConfig(bytes.NewReader(b))
	if e != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > side || cfg.Height > side || int64(cfg.Width)*int64(cfg.Height) > int64(pixelBudget) {
		return nil, 0, malformed
	}
	reader := bytes.NewReader(b)
	if _, e := png.Decode(reader); e != nil || reader.Len() != 0 {
		return nil, 0, malformed
	}
	return b, cfg.Width * cfg.Height, nil
}
