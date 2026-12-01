package cloud

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUsagePreservesLegacyMemberMatchingAndStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"PRODUCT":"first","product":"last"} {"ignored":true}`)
	}))
	defer server.Close()
	client := New(Config{BaseURL: server.URL, Token: tokenFunc("token"), HTTPClient: server.Client()})
	result, err := client.Usage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Product != "last" {
		t.Fatalf("product = %q, want last", result.Product)
	}
}
