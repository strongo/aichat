package decision

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func TestAttemptPreservesLegacyDurationWire(t *testing.T) {
	for _, latency := range []time.Duration{0, 123456789 * time.Nanosecond, -time.Nanosecond} {
		attempt := Attempt{Provider: "<provider>&", Outcome: AttemptDecided, Latency: latency}
		ms := latency.Milliseconds()
		want, err := json.Marshal(attemptWire{attempt.Provider, attempt.Outcome, "", latency, &ms, "", nil})
		if err != nil {
			t.Fatal(err)
		}
		got, err := attempt.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("JSON = %s, legacy = %s", got, want)
		}
	}
	var attempt Attempt
	if err := attempt.UnmarshalJSON([]byte(`{"PROVIDER":"first","provider":"last","latency":123456789}`)); err != nil {
		t.Fatal(err)
	}
	if attempt.Provider != "last" || attempt.Latency != 123456789*time.Nanosecond {
		t.Fatalf("attempt = %+v, want last with legacy nanosecond duration", attempt)
	}
}
