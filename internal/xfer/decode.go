package xfer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Decode entries one at a time. Unmarshalling the whole slice first permits
// millions of tiny JSON objects to exhaust memory before validate sees them.
func decodeManifest(data []byte) (Manifest, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	var m Manifest
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return m, errors.New("xfer: manifest must be an object")
	}
	seen := make(map[string]bool)
	for d.More() {
		token, err = d.Token()
		if err != nil {
			return m, err
		}
		key, ok := token.(string)
		if !ok || seen[key] {
			return m, errors.New("xfer: duplicate or invalid manifest field")
		}
		seen[key] = true
		var field any
		switch key {
		case "ID":
			field = &m.ID
		case "Purpose":
			field = &m.Purpose
		case "Text":
			field = &m.Text
		case "HTML":
			field = &m.HTML
		case "RTF":
			field = &m.RTF
		case "PNGSize":
			field = &m.PNGSize
		case "TotalBytes":
			field = &m.TotalBytes
		case "Entries":
			m.Entries, err = decodeEntries(d, MaxEntries)
			if err != nil {
				return m, err
			}
			continue
		default:
			return m, fmt.Errorf("xfer: unknown manifest field %q", key)
		}
		if err = d.Decode(field); err != nil {
			return m, err
		}
	}
	if _, err = d.Token(); err != nil {
		return m, err
	}
	if _, err = d.Token(); err != io.EOF {
		return m, errors.New("xfer: trailing manifest data")
	}
	return m, nil
}

func decodeEntries(d *json.Decoder, limit int) ([]Entry, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	if token == nil { // JSON produced by Send for an empty slice
		return nil, nil
	}
	if token != json.Delim('[') {
		return nil, errors.New("xfer: entries must be an array")
	}
	var entries []Entry
	for d.More() {
		if len(entries) == limit {
			return nil, errors.New("xfer: entry count limit exceeded while decoding")
		}
		var e Entry
		if err := d.Decode(&e); err != nil {
			return nil, err
		}
		if len(e.Path) > maxPathBytes {
			return nil, errors.New("xfer: entry path too long")
		}
		entries = append(entries, e)
	}
	_, err = d.Token()
	return entries, err
}
