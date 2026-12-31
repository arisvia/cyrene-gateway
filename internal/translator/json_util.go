package translator

import (
	"bytes"
	"encoding/json"
)

// MarshalJSONNoEscape marshals v to JSON without HTML-escaping '<', '>', or '&'.
// Standard json.Marshal rewrites XML/HTML prompt tags (e.g. <system>, <code>, &amp;)
// to \u003c/\u003e/\u0026, which subtly alters wire bytes and breaks prompt-cache
// prefix matching across protocols.
func MarshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// UnmarshalJSONPreserveNumbers decodes JSON with UseNumber() so 64-bit integer IDs
// inside tool-call arguments survive round-trips without float64 precision loss or
// scientific-notation formatting.
func UnmarshalJSONPreserveNumbers(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}
