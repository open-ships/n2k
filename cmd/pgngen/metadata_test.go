package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// An unmodeled field attribute can silently change record boundaries.
func TestPinnedFieldAttributes(t *testing.T) {
	data, err := os.ReadFile("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var source struct {
		PGNs []struct {
			Id     string
			Fields json.RawMessage
		}
	}
	if err := json.Unmarshal(data, &source); err != nil {
		t.Fatal(err)
	}
	for _, p := range source.PGNs {
		if len(p.Fields) == 0 {
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(p.Fields))
		decoder.DisallowUnknownFields()
		var fields []sourceField
		if err := decoder.Decode(&fields); err != nil {
			t.Fatalf("fields of %s: %v", p.Id, err)
		}
	}
}

func TestMetadataScalars(t *testing.T) {
	b := metadataWriter{scalars: make(map[string]int)}
	writeOptional(&b, "Missing", (*int)(nil))
	writeOptional(&b, "Length", new(0))
	writeOptional(&b, "MinLength", new(0))
	writeOptional(&b, "Priority", new(uint8(0)))
	if got := b.out.String(); got != ", Length:&meta0, MinLength:&meta0, Priority:&meta1" {
		t.Fatalf("unexpected references: %s", got)
	}
	if got := b.declarations.String(); got != "var meta0 = int(0)\nvar meta1 = uint8(0)\n" {
		t.Fatalf("unexpected scalar declarations: %s", got)
	}
}
