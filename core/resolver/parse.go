package resolver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// ParseIntent reads an ubx:intent/v1 document. A field that the format does not
// have is refused, and not left out: the proposal would say less than the author
// wrote.
func ParseIntent(raw []byte) (*IntentFile, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var intent IntentFile
	if err := dec.Decode(&intent); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("there is more after the end of the document")
	}
	return &intent, nil
}
