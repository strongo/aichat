package openairesponses

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestRequestPreservesLegacyJSONShape(t *testing.T) {
	for _, body := range []responseRequestBody{
		{Model: "model", Stream: true},
		{Model: "model", Input: []inputItem{messageItem("user", "<hello>&")}, Tools: []toolDef{{
			Type: "function", Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`),
		}}},
	} {
		want, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		got, err := marshalJSON(body)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("JSON = %s, legacy = %s", got, want)
		}
	}
}
