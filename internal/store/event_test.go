package store_test

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestAppendEventRowMatchesStoredJSON(t *testing.T) {
	st, ctx := newStore(t)
	for _, tc := range []struct {
		name   string
		value  any
		stored *string
	}{
		{"nil", nil, nil},
		{"typed nil", (*int)(nil), p("null")},
		{"string", "item", p(`"item"`)},
		{"raw object", json.RawMessage(`{"episode":1}`), p(`{"episode":1}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row, err := st.AppendEventRow(ctx, "test.event", tc.value)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := st.EventsSince(ctx, row.ID-1, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || !reflect.DeepEqual(row, rows[0]) {
				t.Fatalf("insert returned %+v, stored rows %+v", row, rows)
			}
			if !reflect.DeepEqual(row.Payload, tc.stored) {
				t.Errorf("stored payload = %v, want %v", row.Payload, tc.stored)
			}
			if row.ID <= 0 || row.At == nil || *row.At <= 0 || row.Topic == nil || *row.Topic != "test.event" {
				t.Errorf("unexpected event metadata %+v", row)
			}
		})
	}
}
