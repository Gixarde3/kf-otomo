package rules

import (
	"bytes"
	"encoding/json"
)

// marshalNoEscape encodes v without HTML escaping, so an item id or a class name that contains
// a character the encoder would escape is written back exactly as it was read. Documents
// round-trip through this service (the admin UI reads back what it saved), so a silent rewrite
// would show an operator a value they did not type.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
