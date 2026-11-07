package devtool

import (
	"bytes"
	"encoding/json"
)

// unmarshalStrict rejects unknown fields, so a misspelled key in a config file is an error.
func unmarshalStrict(data []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(into)
}
