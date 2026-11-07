package anthropic

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/strongo/aichat/ai"
)

func sseWrite(w http.ResponseWriter, event, data string) {
	_, _ = io.WriteString(w, "event: "+event+"\ndata: "+data+"\n\n")
	w.(http.Flusher).Flush()
}

func TestStream_BasicTextAndUsage(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "sk-ant" {
			t.Errorf("x-api-key = %q", r.Header.Get("x-api-key"))
		}
		if r.Header.Get("anthropic-version") != apiVersion {
			t.Errorf("anthropic-version = %q", r.Header.Get("anthropic-version"))
		}
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_start", `{"type":"message_start","message":{"model":"claude-haiku-4-5-20251001","usage":{"input_tokens":20,"cache_read_input_tokens":5,"cache_creation_input_tokens":2}}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hello"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":", world"}}`)
		sseWrite(w, "message_delta", `{"type":"message_delta","usage":{"output_tokens":7}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-haiku-4-5-20251001"})
	if p.Name() != "anthropic" {
		t.Fatalf("Name() = %q", p.Name())
	}
	text, structured, usage, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{
		Messages: []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
	}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if text != "Hello, world" {
		t.Errorf("text = %q", text)
	}
	if structured != nil {
		t.Errorf("structured = %s, want nil", structured)
	}
	if usage == nil || usage.InputTokens != 20 || usage.OutputTokens != 7 || usage.CacheReadTokens != 5 || usage.CacheWriteTokens != 2 {
		t.Errorf("usage = %+v", usage)
	}
	if gotBody.MaxTokens != defaultMax {
		t.Errorf("MaxTokens = %d, want default %d", gotBody.MaxTokens, defaultMax)
	}
}

func TestStream_DefaultModelWhenUnset(t *testing.T) {
	var gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body messagesRequestBody
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		gotModel = body.Model
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if gotModel != defaultModel {
		t.Errorf("gotModel = %q, want %q", gotModel, defaultModel)
	}
}

func TestStream_SystemCacheControlOnLastStaticBlock(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	req := ai.ChatRequest{
		System: "You are helpful.",
		Context: []ai.ContextBlock{
			{Scope: "s", Kind: ai.ContextStatic, Name: "skillA", Text: "static A"},
			{Scope: "s", Kind: ai.ContextStatic, Name: "skillB", Text: "static B"},
			{Scope: "s", Kind: ai.ContextDynamic, Name: "now", Text: "dyn now"},
		},
		Messages: []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
	}
	_, _, _, err := ai.Collect(p.Stream(context.Background(), req))
	if err != nil {
		t.Fatal(err)
	}
	// system blocks: [system, staticA, staticB(cache)] -- dynamic must NOT
	// be in the cached system prefix at all (see M7: dynamic context must
	// not precede history).
	if len(gotBody.System) != 3 {
		t.Fatalf("System blocks = %+v", gotBody.System)
	}
	if !strings.Contains(gotBody.System[0].Text, "You are helpful.") {
		t.Errorf("System[0] = %+v", gotBody.System[0])
	}
	if gotBody.System[0].CacheControl != nil {
		t.Errorf("System[0].CacheControl must be nil (not the last static block)")
	}
	if !strings.Contains(gotBody.System[1].Text, "static A") || gotBody.System[1].CacheControl != nil {
		t.Errorf("System[1] = %+v", gotBody.System[1])
	}
	if !strings.Contains(gotBody.System[2].Text, "static B") {
		t.Errorf("System[2] = %+v", gotBody.System[2])
	}
	if gotBody.System[2].CacheControl == nil || gotBody.System[2].CacheControl.Type != "ephemeral" {
		t.Errorf("System[2].CacheControl = %+v, want ephemeral on the LAST static block", gotBody.System[2].CacheControl)
	}
	if len(gotBody.Messages) != 1 || len(gotBody.Messages[0].Content) != 1 {
		t.Fatalf("Messages = %+v", gotBody.Messages)
	}
	msgText := gotBody.Messages[0].Content[0].Text
	if !strings.Contains(msgText, "dyn now") {
		t.Errorf("dynamic context must be spliced into the last (current-turn) message: %q", msgText)
	}
	if !strings.HasSuffix(msgText, "hi") {
		t.Errorf("last message must still end with the original user text: %q", msgText)
	}
}

func TestStream_CacheControlOnLastHistoryMessage(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	req := ai.ChatRequest{
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "first"},
			{Role: ai.RoleAssistant, Text: "reply"},
			{Role: ai.RoleUser, Text: "second"},
		},
	}
	_, _, _, err := ai.Collect(p.Stream(context.Background(), req))
	if err != nil {
		t.Fatal(err)
	}
	if len(gotBody.Messages) != 3 {
		t.Fatalf("Messages = %+v", gotBody.Messages)
	}
	// The last message BEFORE the final turn (index len-2, "reply") must
	// carry cache_control so the history itself is cached, not just system.
	histLast := gotBody.Messages[1].Content[0]
	if histLast.CacheControl == nil || histLast.CacheControl.Type != "ephemeral" {
		t.Errorf("Messages[1] (last history message) CacheControl = %+v, want ephemeral", histLast.CacheControl)
	}
	if gotBody.Messages[0].Content[0].CacheControl != nil {
		t.Errorf("Messages[0] must not carry cache_control")
	}
	if gotBody.Messages[2].Content[0].CacheControl != nil {
		t.Errorf("Messages[2] (current turn) must not carry cache_control")
	}
}

func TestStream_ResponseSchemaInstructsAndParses(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"`+"```json\\n"+`"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"{\"a\":1}\n"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"`+"```"+`"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	req := ai.ChatRequest{ResponseSchema: jsontext.Value(`{"type":"object"}`)}
	_, structured, _, err := ai.Collect(p.Stream(context.Background(), req))
	if err != nil {
		t.Fatal(err)
	}
	if string(structured) != `{"a":1}` {
		t.Errorf("structured = %s", structured)
	}
	last := gotBody.System[len(gotBody.System)-1]
	if !strings.Contains(last.Text, "JSON Schema") || !strings.Contains(last.Text, `"type":"object"`) {
		t.Errorf("last system block should instruct schema-only JSON reply: %q", last.Text)
	}
}

func TestStream_HTTPErrorMapping(t *testing.T) {
	cases := []struct {
		status       int
		wantCode     string
		wantRetryVal bool
	}{
		{http.StatusUnauthorized, ai.ErrCodeAuth, false},
		{http.StatusForbidden, ai.ErrCodeAuth, false},
		{http.StatusTooManyRequests, ai.ErrCodeRateLimited, true},
		{http.StatusInternalServerError, ai.ErrCodeUpstream, true},
		{http.StatusBadRequest, ai.ErrCodeInvalid, false},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
		}))
		p := New(Config{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()})
		_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
		srv.Close()
		var aiErr *ai.Error
		if !errors.As(err, &aiErr) {
			t.Fatalf("status %d: err = %v, want *ai.Error", c.status, err)
		}
		if aiErr.Code != c.wantCode {
			t.Errorf("status %d: Code = %q, want %q", c.status, aiErr.Code, c.wantCode)
		}
		if aiErr.Retryable != c.wantRetryVal {
			t.Errorf("status %d: Retryable = %v, want %v", c.status, aiErr.Retryable, c.wantRetryVal)
		}
	}
}

func TestStream_StreamErrorEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial"}}`)
		sseWrite(w, "error", `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	text, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) || aiErr.Message != "overloaded" {
		t.Fatalf("err = %v", err)
	}
	if text != "partial" {
		t.Errorf("text = %q", text)
	}
}

func TestStream_RetriesOnlyBeforeFirstByte(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"try again"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	text, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if text != "ok" {
		t.Errorf("text = %q", text)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

func TestStream_TruncatedWithoutMessageStopIsFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial"}}`)
		// connection ends without message_stop.
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	text, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) || aiErr.Code != ai.ErrCodeUpstream {
		t.Fatalf("err = %v, want upstream truncation error", err)
	}
	if text != "partial" {
		t.Errorf("text = %q", text)
	}
}

func TestStream_MaxTokensFatalOnlyWithSchema(t *testing.T) {
	newSrv := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial"}}`)
			sseWrite(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":5}}`)
			sseWrite(w, "message_stop", `{"type":"message_stop"}`)
		}))
	}

	srv1 := newSrv()
	defer srv1.Close()
	p1 := New(Config{BaseURL: srv1.URL, APIKey: "k"})
	_, _, _, err := ai.Collect(p1.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatalf("without ResponseSchema, stop_reason=max_tokens must not be fatal: %v", err)
	}

	srv2 := newSrv()
	defer srv2.Close()
	p2 := New(Config{BaseURL: srv2.URL, APIKey: "k"})
	_, _, _, err = ai.Collect(p2.Stream(context.Background(), ai.ChatRequest{ResponseSchema: jsontext.Value(`{}`)}))
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) {
		t.Fatalf("with ResponseSchema, stop_reason=max_tokens must be fatal: %v", err)
	}
}

func TestStream_PingEventTolerated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "ping", `{"type":"ping"}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	text, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if text != "ok" {
		t.Errorf("text = %q", text)
	}
}

func TestMergeUsage_DoesNotClobberWithZeroFields(t *testing.T) {
	prev := &ai.Usage{InputTokens: 20, CacheReadTokens: 5, CacheWriteTokens: 2}
	next := &ai.Usage{OutputTokens: 7} // message_delta typically carries only this
	got := mergeUsage(prev, next)
	if got.InputTokens != 20 || got.CacheReadTokens != 5 || got.CacheWriteTokens != 2 {
		t.Errorf("mergeUsage clobbered earlier fields: %+v", got)
	}
	if got.OutputTokens != 7 {
		t.Errorf("mergeUsage did not take the newer field: %+v", got)
	}
}

func TestStream_CtxCancelMidBodyIsCanceled(t *testing.T) {
	started := make(chan struct{})
	disconnected := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial"}}`)
		close(started)
		<-r.Context().Done()
		close(disconnected)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	_, _, _, err := ai.Collect(p.Stream(ctx, ai.ChatRequest{}))
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) || aiErr.Code != ai.ErrCodeCanceled {
		t.Fatalf("err = %v, want ErrCodeCanceled", err)
	}
	if aiErr.Retryable {
		t.Error("a cancellation must never be retryable")
	}
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("server never observed the client disconnect")
	}
}

func TestStream_RetryAfterHonouredOn429(t *testing.T) {
	attempts := 0
	var firstAttempt, secondAttempt time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			firstAttempt = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
			return
		}
		secondAttempt = time.Now()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	if secondAttempt.Sub(firstAttempt) < 900*time.Millisecond {
		t.Errorf("retry happened after %v, want >= ~1s (Retry-After: 1)", secondAttempt.Sub(firstAttempt))
	}
}

func TestStream_429BillingErrorNotRetried(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"billing_error","message":"Your credit balance is too low to access the Anthropic API"}}`))
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	start := time.Now()
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	elapsed := time.Since(start)
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) || aiErr.Code != ai.ErrCodeQuota {
		t.Fatalf("err = %v, want ErrCodeQuota", err)
	}
	if aiErr.Retryable {
		t.Error("a billing-exhausted 429 must not be retryable")
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1 (must not retry billing exhaustion)", attempts)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("elapsed = %v, want fast (no Retry-After wait for a non-retryable error)", elapsed)
	}
}

func TestStream_NoRetryAfterWaitOnLastAttempt(t *testing.T) {
	// Mirrors ai/openaicompat's equivalent test: with the default
	// MaxAttempts=3, WaitOnRetryAfter is eligible to fire after attempts 1
	// and 2 ("not last") but MUST NOT fire after attempt 3 (the last) --
	// there's no attempt 4 to time a gap against, so this asserts on TOTAL
	// elapsed: two honoured ~2s waits plus small backoff+jitter lands well
	// under the headroom a bogus THIRD wait would add.
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"try again later"}}`))
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	start := time.Now()
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected an error after exhausting retries")
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (default MaxAttempts)", attempts)
	}
	if elapsed >= 5800*time.Millisecond {
		t.Errorf("elapsed = %v, want well under a 3rd Retry-After wait -- it must not be honoured on the last attempt", elapsed)
	}
	if elapsed < 3500*time.Millisecond {
		t.Errorf("elapsed = %v, want >= ~4s (Retry-After honoured on the two non-final attempts)", elapsed)
	}
}

func TestMessagesURL_TolerantOfTrailingV1(t *testing.T) {
	cases := map[string]string{
		"https://api.anthropic.com":     "https://api.anthropic.com/v1/messages",
		"https://api.anthropic.com/":    "https://api.anthropic.com/v1/messages",
		"https://api.anthropic.com/v1":  "https://api.anthropic.com/v1/messages",
		"https://api.anthropic.com/v1/": "https://api.anthropic.com/v1/messages",
	}
	for in, want := range cases {
		if got := messagesURL(in); got != want {
			t.Errorf("messagesURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStream_TrailingV1BaseURLDoesNotDoubleUp(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL + "/v1/", APIKey: "k"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/messages" {
		t.Errorf("path = %q, want %q (BaseURL's own trailing /v1/ must not double up)", gotPath, "/v1/messages")
	}
}

func TestNew_PanicsWithoutBaseURL(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic for missing BaseURL")
		}
	}()
	New(Config{})
}

func TestStream_ToolCallsAssembledFromInputJSONDeltasTwoParallel(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_start", `{"type":"message_start","message":{"model":"claude-haiku-4-5-20251001","usage":{"input_tokens":10}}}`)
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_a","name":"run_tugql"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"sql\":"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"select 1\"}"}}`)
		sseWrite(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_b","name":"find_bookmarks"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"x\"}"}}`)
		sseWrite(w, "content_block_stop", `{"type":"content_block_stop","index":1}`)
		sseWrite(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":8}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-haiku-4-5-20251001"})
	req := ai.ChatRequest{
		Messages: []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
		Tools: []ai.Tool{
			{Name: "run_tugql", Schema: jsontext.Value(`{"type":"object"}`)},
			{Name: "find_bookmarks", Schema: jsontext.Value(`{"type":"object"}`)},
		},
		ToolChoice: ai.ToolChoiceAuto,
	}

	var calls []ai.ToolCall
	var stopReason string
	for ev, err := range p.Stream(context.Background(), req) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		switch ev.Type {
		case ai.EventToolCall:
			calls = append(calls, *ev.ToolCall)
		case ai.EventCompleted:
			stopReason = ev.StopReason
		}
	}

	if len(calls) != 2 {
		t.Fatalf("got %d tool calls, want 2: %+v", len(calls), calls)
	}
	if calls[0].ID != "call_a" || calls[0].Name != "run_tugql" || string(calls[0].Arguments) != `{"sql":"select 1"}` {
		t.Errorf("call[0] = %+v", calls[0])
	}
	if calls[1].ID != "call_b" || calls[1].Name != "find_bookmarks" || string(calls[1].Arguments) != `{"q":"x"}` {
		t.Errorf("call[1] = %+v", calls[1])
	}
	if stopReason != ai.StopReasonToolCalls {
		t.Errorf("StopReason = %q, want %q", stopReason, ai.StopReasonToolCalls)
	}
	if gotBody.ToolChoice == nil || gotBody.ToolChoice.Type != "auto" {
		t.Errorf("tool_choice = %+v, want auto", gotBody.ToolChoice)
	}
	if len(gotBody.Tools) != 2 || gotBody.Tools[0].Name != "run_tugql" {
		t.Errorf("tools = %+v", gotBody.Tools)
	}
}

func TestStream_ToolResultMessagesMergedAndReasoningSetsThinkingBudget(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"done"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-haiku-4-5-20251001"})
	req := ai.ChatRequest{
		Reasoning: ai.ReasoningMedium,
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "hi"},
			{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{
				{ID: "call_a", Name: "run_tugql", Arguments: jsontext.Value(`{"sql":"select 1"}`)},
				{ID: "call_b", Name: "find_bookmarks", Arguments: jsontext.Value(`{}`)},
			}},
			// Two consecutive RoleTool source messages must merge into ONE
			// wire "user" message.
			{Role: ai.RoleTool, ToolResults: []ai.ToolResult{{CallID: "call_a", Content: "1 row"}}},
			{Role: ai.RoleTool, ToolResults: []ai.ToolResult{{CallID: "call_b", Content: "not found", IsError: true}}},
		},
	}
	_, _, _, err := ai.Collect(p.Stream(context.Background(), req))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	if len(gotBody.Messages) != 3 {
		t.Fatalf("got %d wire messages, want 3 (user, assistant tool_use, merged user tool_result): %+v", len(gotBody.Messages), gotBody.Messages)
	}
	asst := gotBody.Messages[1]
	if asst.Role != "assistant" || len(asst.Content) != 2 {
		t.Fatalf("assistant message = %+v", asst)
	}
	if asst.Content[0].Type != "tool_use" || asst.Content[0].ID != "call_a" {
		t.Errorf("assistant block[0] = %+v", asst.Content[0])
	}
	merged := gotBody.Messages[2]
	if merged.Role != "user" || len(merged.Content) != 2 {
		t.Fatalf("merged tool_result message = %+v", merged)
	}
	if merged.Content[0].ToolUseID != "call_a" || merged.Content[0].Content != "1 row" || merged.Content[0].IsError {
		t.Errorf("tool_result[0] = %+v", merged.Content[0])
	}
	if merged.Content[1].ToolUseID != "call_b" || !merged.Content[1].IsError {
		t.Errorf("tool_result[1] = %+v", merged.Content[1])
	}

	if gotBody.Thinking == nil || gotBody.Thinking.Type != "enabled" || gotBody.Thinking.BudgetTokens != 4096 {
		t.Errorf("thinking = %+v, want enabled/4096", gotBody.Thinking)
	}
	if gotBody.MaxTokens <= gotBody.Thinking.BudgetTokens {
		t.Errorf("MaxTokens = %d, want > budget_tokens %d", gotBody.MaxTokens, gotBody.Thinking.BudgetTokens)
	}
}

func TestStream_ThinkingBlockCapturedAndReplayedVerbatim(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm, "}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let's see."}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-xyz"}}`)
		sseWrite(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_1","name":"noop"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
		sseWrite(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-haiku-4-5-20251001"})
	req := ai.ChatRequest{
		Reasoning: ai.ReasoningLow,
		Messages:  []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
		Tools:     []ai.Tool{{Name: "noop"}},
	}

	var providerState jsontext.Value
	for ev, err := range p.Stream(context.Background(), req) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if ev.Type == ai.EventCompleted {
			providerState = ev.ProviderState
		}
		// thinking_delta/signature_delta must never surface as text.
		if ev.Type == ai.EventTextDelta {
			t.Errorf("unexpected EventTextDelta: %q (thinking must not be emitted as text)", ev.Text)
		}
	}
	if len(providerState) == 0 {
		t.Fatal("expected Event.ProviderState to carry the captured thinking block")
	}

	// Feed it back on a follow-up assistant message and confirm buildMessages
	// replays it verbatim, ahead of the tool_use block.
	followUp := ai.ChatRequest{
		Reasoning: ai.ReasoningLow,
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "hi"},
			{
				Role:          ai.RoleAssistant,
				ToolCalls:     []ai.ToolCall{{ID: "call_1", Name: "noop", Arguments: jsontext.Value(`{}`)}},
				ProviderState: providerState,
			},
			{Role: ai.RoleTool, ToolResults: []ai.ToolResult{{CallID: "call_1", Content: "ok"}}},
		},
	}
	msgs := buildMessages(followUp)
	var assistant *wireMessage
	for i := range msgs {
		if msgs[i].Role == "assistant" {
			assistant = &msgs[i]
			break
		}
	}
	if assistant == nil {
		t.Fatal("no assistant wire message")
	}
	if len(assistant.Content) < 2 {
		t.Fatalf("assistant.Content = %+v, want [thinking, tool_use]", assistant.Content)
	}
	if assistant.Content[0].Type != "thinking" {
		t.Fatalf("Content[0].Type = %q, want thinking (must precede tool_use)", assistant.Content[0].Type)
	}
	if assistant.Content[0].Signature != "sig-xyz" {
		t.Errorf("Signature = %q, want unmodified sig-xyz", assistant.Content[0].Signature)
	}
	if assistant.Content[0].Thinking != "hmm, let's see." {
		t.Errorf("Thinking = %q, want the concatenated deltas unmodified", assistant.Content[0].Thinking)
	}
	if assistant.Content[1].Type != "tool_use" {
		t.Errorf("Content[1].Type = %q, want tool_use", assistant.Content[1].Type)
	}
}

func TestThinkingModeAdaptive_PerModelFamily(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		{"claude-opus-5", true},
		{"claude-opus-5-5", true},
		{"claude-opus-4-8", true},
		{"claude-opus-4-7", true},
		{"claude-opus-4-6", true},
		{"claude-opus-4-5", false},
		{"claude-sonnet-5", true},
		{"claude-sonnet-4-6", true},
		{"claude-sonnet-4-5", false},
		{"claude-fable-5", true},
		{"claude-fable-5-1", true},
		{"claude-haiku-4-5", false},
		{"claude-haiku-4-5-20251001", false},
		{"claude-opus-6-1", true},             // unrecognised future id: default adaptive
		{"some-custom-anthropic-model", true}, // unrecognised: default adaptive
		// m4 (r2 review): Claude 3.x ids put the family AFTER the version
		// ("claude-3[-<minor>]-<family>"), never matching modelFamilyRe --
		// every one of them is legacy budget_tokens, none are adaptive.
		{"claude-3-7-sonnet-20250219", false},
		{"claude-3-7-sonnet", false},
		{"claude-3-5-haiku-20241022", false},
		{"claude-3-5-haiku", false},
		{"claude-3-opus-20240229", false},
		{"claude-3-opus", false},
		{"claude-3-5-sonnet-20241022", false},
		{"claude-3-5-sonnet-20240620", false},
		{"claude-3-sonnet-20240229", false},
		{"claude-3-haiku-20240307", false},
	}
	for _, c := range cases {
		if got := thinkingModeAdaptive(c.model); got != c.want {
			t.Errorf("thinkingModeAdaptive(%q) = %v, want %v", c.model, got, c.want)
		}
	}
}

func TestStream_AdaptiveThinkingUsesOutputConfigEffortNotBudgetTokens(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-opus-5"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{
		Reasoning: ai.ReasoningHigh,
		Messages:  []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
	}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if gotBody.Thinking == nil || gotBody.Thinking.Type != "adaptive" {
		t.Fatalf("Thinking = %+v, want {Type: adaptive}", gotBody.Thinking)
	}
	if gotBody.Thinking.BudgetTokens != 0 {
		t.Errorf("BudgetTokens = %d, want 0 (adaptive form carries no budget)", gotBody.Thinking.BudgetTokens)
	}
	if gotBody.OutputConfig == nil || gotBody.OutputConfig.Effort != "high" {
		t.Errorf("OutputConfig = %+v, want {Effort: high}", gotBody.OutputConfig)
	}
	// N3 (r2 review): defaultMax (2048) leaves adaptive thinking almost no
	// room to answer after reasoning; the caller left MaxTokens unset, so
	// the adapter must raise its default to 16000.
	if gotBody.MaxTokens != 16000 {
		t.Errorf("MaxTokens = %d, want 16000 (N3 default for adaptive thinking with MaxTokens unset)", gotBody.MaxTokens)
	}
}

// TestStream_AdaptiveThinkingKeepsCallerMaxTokensWhenSet covers N3's M8
// interaction: the 16000 default only applies when the caller left
// MaxTokens unset; an explicit (even smaller) caller MaxTokens is still
// never raised.
func TestStream_AdaptiveThinkingKeepsCallerMaxTokensWhenSet(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-opus-5"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{
		Reasoning: ai.ReasoningHigh,
		MaxTokens: 5000,
		Messages:  []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
	}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if gotBody.MaxTokens != 5000 {
		t.Errorf("MaxTokens = %d, want unchanged at the caller's 5000, not raised to 16000", gotBody.MaxTokens)
	}
}

// TestStream_AdaptiveModelDefaultsMaxTokensEvenWithReasoningUnset is r3's
// regression test for the N3 remainder: claude-opus-5 (and the rest of the
// adaptive-thinking family) thinks BY DEFAULT even when Reasoning is left
// "" -- the 16000 MaxTokens default must not be gated on
// reasoningBudgets[req.Reasoning] (which has no "" entry), or Reasoning:""
// on an adaptive model silently gets defaultMax's 2048 instead.
func TestStream_AdaptiveModelDefaultsMaxTokensEvenWithReasoningUnset(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-opus-5"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{
		// Reasoning deliberately left unset.
		Messages: []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
	}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if gotBody.MaxTokens != 16000 {
		t.Errorf("MaxTokens = %d, want 16000 (claude-opus-5 thinks by default even with Reasoning unset)", gotBody.MaxTokens)
	}
	if gotBody.Thinking != nil {
		t.Errorf("Thinking = %+v, want nil: Reasoning unset means no explicit thinking config is sent, only the MaxTokens default changes", gotBody.Thinking)
	}
}

// TestStream_LegacyThinkingDefaultMaxTokensIsBudgetPlus4096CappedAt16000 is
// N3's regression test for the legacy budget_tokens form: with MaxTokens
// left unset, the default is budget+4096, capped at 16000.
func TestStream_LegacyThinkingDefaultMaxTokensIsBudgetPlus4096CappedAt16000(t *testing.T) {
	cases := []struct {
		name       string
		reasoning  string
		wantBudget int
		wantMax    int
	}{
		{"low", ai.ReasoningLow, 1024, 1024 + 4096},
		{"medium", ai.ReasoningMedium, 4096, 4096 + 4096},
		// high's budget (16000) + 4096 = 20096, over the 16000 cap; the cap
		// can never drop AT or below the budget itself (Anthropic requires
		// budget_tokens < max_tokens), so this falls back to budget+1024.
		{"high", ai.ReasoningHigh, 16000, 16000 + 1024},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody messagesRequestBody
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(b, &gotBody); err != nil {
					t.Fatal(err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
				sseWrite(w, "message_stop", `{"type":"message_stop"}`)
			}))
			defer srv.Close()

			p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-haiku-4-5-20251001"})
			_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{
				Reasoning: tc.reasoning,
				Messages:  []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
			}))
			if err != nil {
				t.Fatalf("Collect: %v", err)
			}
			if gotBody.Thinking == nil || gotBody.Thinking.BudgetTokens != tc.wantBudget {
				t.Fatalf("BudgetTokens = %+v, want %d", gotBody.Thinking, tc.wantBudget)
			}
			if gotBody.MaxTokens != tc.wantMax {
				t.Errorf("MaxTokens = %d, want %d", gotBody.MaxTokens, tc.wantMax)
			}
			if gotBody.MaxTokens <= gotBody.Thinking.BudgetTokens {
				t.Errorf("MaxTokens (%d) must be greater than BudgetTokens (%d)", gotBody.MaxTokens, gotBody.Thinking.BudgetTokens)
			}
		})
	}
}

func TestStream_LegacyThinkingNeverRaisesCallerMaxTokensShrinksBudgetInstead(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	// Reasoning "high" wants a 16000 budget, but the CALLER set MaxTokens to
	// only 3000: MaxTokens must stay exactly 3000 (never raised), and the
	// budget must shrink to fit under it (3000-1024=1976), never below the
	// 1024 floor.
	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-haiku-4-5-20251001"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{
		Reasoning: ai.ReasoningHigh,
		MaxTokens: 3000,
		Messages:  []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
	}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if gotBody.MaxTokens != 3000 {
		t.Errorf("MaxTokens = %d, want unchanged at the caller's 3000", gotBody.MaxTokens)
	}
	if gotBody.Thinking == nil || gotBody.Thinking.Type != "enabled" {
		t.Fatalf("Thinking = %+v, want {Type: enabled}", gotBody.Thinking)
	}
	if gotBody.Thinking.BudgetTokens != 1976 {
		t.Errorf("BudgetTokens = %d, want 1976 (shrunk to fit under the caller's MaxTokens)", gotBody.Thinking.BudgetTokens)
	}
}

func TestStream_LegacyThinkingDisabledWhenCallerMaxTokensTooSmall(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-haiku-4-5-20251001"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{
		Reasoning: ai.ReasoningMedium,
		MaxTokens: 1500, // < 2048: no room for a useful budget
		Messages:  []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
	}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if gotBody.MaxTokens != 1500 {
		t.Errorf("MaxTokens = %d, want unchanged at the caller's 1500", gotBody.MaxTokens)
	}
	if gotBody.Thinking != nil {
		t.Errorf("Thinking = %+v, want nil (disabled: too little room to fit a useful budget under the caller's ceiling)", gotBody.Thinking)
	}
}

// TestStream_ProviderStateCapturesEntireContentArrayInterleaved is the r1
// review's B2 regression test: Event.ProviderState must be the ENTIRE
// assistant content array in stream order (thinking/text/tool_use exactly
// as the API returned them), byte-faithful -- including a display:"omitted"
// thinking block whose "thinking" text is the empty string "" (it must
// still round-trip as an explicit "" field, not be dropped), and thinking
// interleaved BETWEEN two tool_use blocks (not just once at the start).
func TestStream_ProviderStateCapturesEntireContentArrayInterleaved(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Block 0: thinking, display "omitted" -- empty thinking text, real signature.
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-1"}}`)
		sseWrite(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
		// Block 1: first tool_use.
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_1","name":"lookup"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":1}"}}`)
		sseWrite(w, "content_block_stop", `{"type":"content_block_stop","index":1}`)
		// Block 2: a SECOND thinking block, interleaved between the two
		// tool_use blocks, with non-empty text this time.
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"thinking"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"now check the other one"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"signature_delta","signature":"sig-2"}}`)
		sseWrite(w, "content_block_stop", `{"type":"content_block_stop","index":2}`)
		// Block 3: second tool_use.
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"call_2","name":"lookup"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"q\":2}"}}`)
		sseWrite(w, "content_block_stop", `{"type":"content_block_stop","index":3}`)
		sseWrite(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-haiku-4-5-20251001"})
	var providerState jsontext.Value
	for ev, err := range p.Stream(context.Background(), ai.ChatRequest{
		Reasoning: ai.ReasoningLow,
		Messages:  []ai.Message{{Role: ai.RoleUser, Text: "hi"}},
		Tools:     []ai.Tool{{Name: "lookup"}},
	}) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if ev.Type == ai.EventCompleted {
			providerState = ev.ProviderState
		}
	}

	var blocks []providerStateBlock
	if err := json.Unmarshal(providerState, &blocks); err != nil {
		t.Fatalf("ProviderState = %s: %v", providerState, err)
	}
	if len(blocks) != 4 {
		t.Fatalf("got %d blocks, want 4 (thinking, tool_use, thinking, tool_use): %+v", len(blocks), blocks)
	}
	wantTypes := []string{"thinking", "tool_use", "thinking", "tool_use"}
	for i, want := range wantTypes {
		if blocks[i].Type != want {
			t.Errorf("blocks[%d].Type = %q, want %q", i, blocks[i].Type, want)
		}
	}
	// Block 0: display-omitted thinking -- Thinking must round-trip as an
	// explicit "" (checked by the field surviving unmarshal, which it does
	// regardless; the real assertion is that "thinking" was PRESENT in the
	// raw JSON, not omitted).
	if blocks[0].Signature != "sig-1" {
		t.Errorf("blocks[0].Signature = %q, want sig-1", blocks[0].Signature)
	}
	if !strings.Contains(string(providerState), `"thinking":""`) {
		t.Errorf("raw ProviderState JSON = %s, want an explicit \"thinking\":\"\" for the display-omitted block (no omitempty)", providerState)
	}
	if blocks[1].ID != "call_1" || string(blocks[1].Input) != `{"q":1}` {
		t.Errorf("blocks[1] = %+v, want call_1/{\"q\":1}", blocks[1])
	}
	if blocks[2].Thinking != "now check the other one" || blocks[2].Signature != "sig-2" {
		t.Errorf("blocks[2] = %+v, want the interleaved thinking text/signature", blocks[2])
	}
	if blocks[3].ID != "call_2" || string(blocks[3].Input) != `{"q":2}` {
		t.Errorf("blocks[3] = %+v, want call_2/{\"q\":2}", blocks[3])
	}

	// Now replay it and confirm buildMessages reproduces the SAME order,
	// bypassing Text/ToolCalls reconstruction entirely.
	followUp := ai.ChatRequest{
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "hi"},
			{
				Role: ai.RoleAssistant,
				// Deliberately WRONG ToolCalls (single call, no thinking) to
				// prove replay uses ProviderState, not this.
				ToolCalls:     []ai.ToolCall{{ID: "call_1", Name: "lookup", Arguments: jsontext.Value(`{}`)}},
				ProviderState: providerState,
			},
		},
	}
	msgs := buildMessages(followUp)
	var assistant *wireMessage
	for i := range msgs {
		if msgs[i].Role == "assistant" {
			assistant = &msgs[i]
		}
	}
	if assistant == nil || len(assistant.Content) != 4 {
		t.Fatalf("replayed assistant content = %+v, want 4 blocks from ProviderState, not rebuilt from ToolCalls", assistant)
	}
	for i, want := range wantTypes {
		if assistant.Content[i].Type != want {
			t.Errorf("replayed Content[%d].Type = %q, want %q", i, assistant.Content[i].Type, want)
		}
	}
	if assistant.Content[3].ID != "call_2" {
		t.Errorf("replayed Content[3].ID = %q, want call_2 (from ProviderState, not the wrong ToolCalls)", assistant.Content[3].ID)
	}
}

func TestBuildMessages_UnknownProviderStateBlockTypeFiltered(t *testing.T) {
	// m3: a ProviderState relayed from an untrusted/foreign origin must only
	// have known block types (thinking, redacted_thinking, text, tool_use)
	// accepted; anything else is dropped.
	ps, _ := json.Marshal([]map[string]any{
		{"type": "thinking", "thinking": "ok", "signature": "sig"},
		{"type": "some_future_block_type", "weird": "data"},
	})
	req := ai.ChatRequest{
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "hi"},
			{Role: ai.RoleAssistant, ProviderState: ps},
		},
	}
	msgs := buildMessages(req)
	var assistant *wireMessage
	for i := range msgs {
		if msgs[i].Role == "assistant" {
			assistant = &msgs[i]
		}
	}
	if assistant == nil || len(assistant.Content) != 1 || assistant.Content[0].Type != "thinking" {
		t.Fatalf("assistant content = %+v, want only the known thinking block", assistant)
	}
}

// TestBuildMessages_EmptyAssistantTurnDroppedNotSentAsEmptyTextBlock covers
// r2's N1: an assistant message with no Text, no ToolCalls and no
// (surviving) ProviderState -- e.g. one ai/agent.Loop appended before its
// own N1 fix, or one built by a caller that doesn't go through ai/agent --
// must never become an empty {"type":"text","text":""} content block (which
// Anthropic rejects); the whole turn is dropped from the wire instead of
// padding it with an empty block.
func TestBuildMessages_EmptyAssistantTurnDroppedNotSentAsEmptyTextBlock(t *testing.T) {
	req := ai.ChatRequest{
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "hi"},
			{Role: ai.RoleAssistant, Text: ""},
			{Role: ai.RoleUser, Text: "still there?"},
		},
	}
	msgs := buildMessages(req)
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		t.Fatalf("assistant message %+v present on the wire, want the empty turn dropped entirely", m)
	}
	if len(msgs) != 2 {
		t.Fatalf("msgs = %+v, want exactly the 2 user messages (empty assistant turn dropped)", msgs)
	}
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == "text" && b.Text == "" {
				t.Errorf("empty text block on the wire: %+v", b)
			}
		}
	}
}

// TestBuildMessages_ReplayedEmptyTextBlockDropped covers N1's ProviderState
// replay path: a captured content array containing a "text" block with no
// text (e.g. a text block opened and immediately stopped with zero deltas)
// must be filtered out of the replay, never sent as an empty text block.
func TestBuildMessages_ReplayedEmptyTextBlockDropped(t *testing.T) {
	ps, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": ""},
		{"type": "tool_use", "id": "call_1", "name": "run_tugql", "input": map[string]any{}},
	})
	req := ai.ChatRequest{
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "hi"},
			{Role: ai.RoleAssistant, ProviderState: ps},
		},
	}
	msgs := buildMessages(req)
	var assistant *wireMessage
	for i := range msgs {
		if msgs[i].Role == "assistant" {
			assistant = &msgs[i]
		}
	}
	if assistant == nil {
		t.Fatal("no assistant message on the wire")
	}
	for _, b := range assistant.Content {
		if b.Type == "text" && b.Text == "" {
			t.Errorf("empty text block replayed onto the wire: %+v", b)
		}
	}
	if len(assistant.Content) != 1 || assistant.Content[0].Type != "tool_use" {
		t.Fatalf("assistant content = %+v, want only the tool_use block (empty text block dropped)", assistant.Content)
	}
}

// TestBuildMessages_ProviderStateReplayScopedToCurrentLoopOnly is the r2
// review's N2 ruling regression test: ProviderState replay applies ONLY to
// assistant turns AFTER the last genuine user text message (the current
// tool-calling loop) -- an assistant turn from an EARLIER loop, even one
// that still carries a ProviderState with thinking blocks, must be rebuilt
// from Text/ToolCalls (no thinking blocks) instead, so a dynamic-context
// edit on the later user message never lands ahead of an earlier turn's
// replayed thinking block.
func TestBuildMessages_ProviderStateReplayScopedToCurrentLoopOnly(t *testing.T) {
	earlierPS, _ := json.Marshal([]map[string]any{
		{"type": "thinking", "thinking": "earlier reasoning", "signature": "sig-old"},
		{"type": "tool_use", "id": "call_old", "name": "run_tugql", "input": map[string]any{"sql": "select 0"}},
	})
	currentPS, _ := json.Marshal([]map[string]any{
		{"type": "thinking", "thinking": "current reasoning", "signature": "sig-new"},
		{"type": "tool_use", "id": "call_new", "name": "run_tugql", "input": map[string]any{"sql": "select 1"}},
	})
	req := ai.ChatRequest{
		Context: []ai.ContextBlock{{Kind: ai.ContextDynamic, Text: "it is Tuesday"}},
		Messages: []ai.Message{
			// Earlier loop, already resolved.
			{Role: ai.RoleUser, Text: "first question"},
			{Role: ai.RoleAssistant, Text: "let me check", ToolCalls: []ai.ToolCall{{ID: "call_old", Name: "run_tugql", Arguments: jsontext.Value(`{"sql":"select 0"}`)}}, ProviderState: earlierPS},
			{Role: ai.RoleTool, ToolResults: []ai.ToolResult{{CallID: "call_old", Content: "0 rows"}}},
			{Role: ai.RoleAssistant, Text: "no rows found"},
			// Current loop: the last genuine user text message, then an
			// in-progress tool call carrying a ProviderState.
			{Role: ai.RoleUser, Text: "second question"},
			{Role: ai.RoleAssistant, Text: "checking again", ToolCalls: []ai.ToolCall{{ID: "call_new", Name: "run_tugql", Arguments: jsontext.Value(`{"sql":"select 1"}`)}}, ProviderState: currentPS},
		},
	}
	msgs := buildMessages(req)

	var assistants []wireMessage
	for _, m := range msgs {
		if m.Role == "assistant" {
			assistants = append(assistants, m)
		}
	}
	if len(assistants) != 3 {
		t.Fatalf("assistants = %+v, want 3 assistant turns", assistants)
	}

	// The EARLIER loop's assistant turn (index 0: "let me check" / call_old)
	// must NOT carry a thinking block, despite having a ProviderState.
	earlier := assistants[0]
	for _, b := range earlier.Content {
		if b.Type == "thinking" {
			t.Errorf("earlier-loop assistant turn replayed a thinking block: %+v", earlier.Content)
		}
	}
	var earlierHasToolUse bool
	for _, b := range earlier.Content {
		if b.Type == "tool_use" && b.ID == "call_old" {
			earlierHasToolUse = true
		}
	}
	if !earlierHasToolUse {
		t.Errorf("earlier-loop assistant turn = %+v, want a rebuilt tool_use for call_old", earlier.Content)
	}

	// The CURRENT loop's assistant turn (the last one, call_new) MUST
	// replay its thinking block verbatim, signature intact.
	current := assistants[len(assistants)-1]
	var sawCurrentThinking bool
	for _, b := range current.Content {
		if b.Type == "thinking" {
			sawCurrentThinking = true
			if b.Signature != "sig-new" || b.Thinking != "current reasoning" {
				t.Errorf("current-loop thinking block = %+v, want verbatim replay", b)
			}
		}
	}
	if !sawCurrentThinking {
		t.Errorf("current-loop assistant turn = %+v, want its thinking block replayed", current.Content)
	}
}

// TestBuildMessages_DynamicContextStaysOnUserMessageAcrossToolTurns is the
// r1 review's M5 regression test: dynamic context must land on the LAST
// genuine user TEXT message, never a tool_result-carrying "user" message
// (Anthropic tool_result blocks also use role:"user"), and must stay on
// the SAME message byte-stable across a multi-step tool-calling turn.
func TestBuildMessages_DynamicContextStaysOnUserMessageAcrossToolTurns(t *testing.T) {
	req := ai.ChatRequest{
		Context: []ai.ContextBlock{{Kind: ai.ContextDynamic, Text: "it is Tuesday"}},
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "how many rows?"},
			{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "call_1", Name: "run_tugql", Arguments: jsontext.Value(`{}`)}}},
			{Role: ai.RoleTool, ToolResults: []ai.ToolResult{{CallID: "call_1", Content: "3 rows"}}},
		},
	}
	msgs := buildMessages(req)

	// The tool_result-carrying "user" message must be untouched.
	toolResultMsg := msgs[len(msgs)-1]
	if !isToolResultMessage(toolResultMsg) {
		t.Fatalf("last message = %+v, want the tool_result message", toolResultMsg)
	}
	for _, b := range toolResultMsg.Content {
		if strings.Contains(b.Content, "it is Tuesday") {
			t.Fatalf("dynamic context leaked into a tool_result block: %+v", b)
		}
	}

	// The genuine user text message must carry it.
	userMsg := msgs[0]
	if userMsg.Role != "user" || len(userMsg.Content) == 0 || !strings.Contains(userMsg.Content[0].Text, "it is Tuesday") {
		t.Fatalf("user message = %+v, want the dynamic context prefix", userMsg)
	}
}

func TestStream_ToolCallMissingIDGetsSynthesized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"noop"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
		sseWrite(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-haiku-4-5-20251001"})
	var call *ai.ToolCall
	for ev, err := range p.Stream(context.Background(), ai.ChatRequest{Messages: []ai.Message{{Role: ai.RoleUser, Text: "hi"}}}) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if ev.Type == ai.EventToolCall {
			call = ev.ToolCall
		}
	}
	if call == nil || call.ID == "" {
		t.Fatalf("call = %+v, want a synthesized non-empty ID", call)
	}
}

// roundTripFunc lets a test build an *http.Response directly, without a real
// network round trip -- used below to force errors New()/httptest can't
// reliably reproduce (an already-canceled request, a mid-body read failure).
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestContentBlock_MarshalJSON_ThinkingKeepsFieldsNonOmitted(t *testing.T) {
	b := contentBlock{Type: "thinking", Thinking: "", Signature: "sig-1"}
	got, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	s := string(got)
	if !strings.Contains(s, `"thinking":""`) {
		t.Errorf("got = %s, want an explicit \"thinking\":\"\" (never omitted for type=thinking)", s)
	}
	if !strings.Contains(s, `"signature":"sig-1"`) {
		t.Errorf("got = %s, want signature present", s)
	}
	// Non-thinking blocks use the plain alias path: an empty Text IS omitted.
	b2 := contentBlock{Type: "text", Text: ""}
	got2, err := json.Marshal(b2)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(got2), `"text":`) {
		t.Errorf("got2 = %s, want an empty Text field omitted for a non-thinking block", got2)
	}
}

func TestAnthropicToolChoice_AllCases(t *testing.T) {
	cases := []struct {
		in   string
		want *toolChoiceWire
	}{
		{"", nil},
		{ai.ToolChoiceAuto, &toolChoiceWire{Type: "auto"}},
		{ai.ToolChoiceNone, &toolChoiceWire{Type: "none"}},
		{ai.ToolChoiceRequired, &toolChoiceWire{Type: "any"}},
		{"specific_tool", &toolChoiceWire{Type: "tool", Name: "specific_tool"}},
	}
	for _, c := range cases {
		got := anthropicToolChoice(c.in)
		if c.want == nil {
			if got != nil {
				t.Errorf("anthropicToolChoice(%q) = %+v, want nil", c.in, got)
			}
			continue
		}
		if got == nil || *got != *c.want {
			t.Errorf("anthropicToolChoice(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
}

func TestStream_MarshalErrorFromInvalidReplayedToolCallArguments(t *testing.T) {
	// An invalid-JSON ToolCall.Arguments (e.g. corrupted before reaching
	// this adapter) makes buildMessages' contentBlock.Input an invalid
	// jsontext.Value; json.Marshal(body) then fails, before any HTTP
	// request is even attempted.
	p := New(Config{BaseURL: "https://unused.example", APIKey: "k"})
	req := ai.ChatRequest{
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "hi"},
			{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{
				{ID: "call_1", Name: "noop", Arguments: jsontext.Value(`{not valid`)},
			}},
		},
	}
	_, _, _, err := ai.Collect(p.Stream(context.Background(), req))
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) || aiErr.Code != ai.ErrCodeInvalid {
		t.Fatalf("err = %v, want ai.Error{Code: ErrCodeInvalid} from the failed json.Marshal", err)
	}
}

func TestStream_ConsumerStopsAtEachEventType(t *testing.T) {
	cases := []struct {
		name     string
		lines    []string // raw SSE frames, in order
		stopType ai.EventType
	}{
		{"Started", nil, ai.EventStarted}, // no body needed; Started fires right after the request succeeds
		{"TextDelta", []string{
			`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		}, ai.EventTextDelta},
		{"ToolCall", []string{
			`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"noop"}}`,
			`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
			`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
		}, ai.EventToolCall},
		{"Usage", []string{
			`event: message_delta` + "\n" + `data: {"type":"message_delta","usage":{"output_tokens":3}}`,
		}, ai.EventUsage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				for _, l := range tc.lines {
					_, _ = io.WriteString(w, l+"\n\n")
				}
				w.(http.Flusher).Flush()
			}))
			defer srv.Close()
			p := New(Config{BaseURL: srv.URL, APIKey: "k"})
			var got []ai.Event
			for ev, err := range p.Stream(context.Background(), ai.ChatRequest{}) {
				got = append(got, ev)
				if err != nil {
					t.Fatalf("unexpected fatal event: %+v", ev)
				}
				if ev.Type == tc.stopType {
					break // yield must return false here, stopping Stream mid-frame
				}
			}
			if len(got) == 0 || got[len(got)-1].Type != tc.stopType {
				t.Fatalf("got = %+v, want the last event to be %v", got, tc.stopType)
			}
		})
	}
}

func TestStream_ToolCallStartsWithRedactedThinkingBlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"opaque-blob"}}`)
		sseWrite(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	var providerState jsontext.Value
	for ev, err := range p.Stream(context.Background(), ai.ChatRequest{}) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if ev.Type == ai.EventCompleted {
			providerState = ev.ProviderState
		}
	}
	if !strings.Contains(string(providerState), `"data":"opaque-blob"`) {
		t.Errorf("providerState = %s, want the redacted_thinking block's opaque Data captured", providerState)
	}
}

func TestStream_ContentBlockDeltaWithNoDeltaFieldIgnored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// content_block_delta with no "delta" key at all.
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	text, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if text != "ok" {
		t.Errorf("text = %q", text)
	}
}

func TestStream_EmptyTextDeltaSkipsYieldButTracksBlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`)
		// An empty text_delta must not surface as an EventTextDelta.
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"real"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	var deltas []string
	for ev, err := range p.Stream(context.Background(), ai.ChatRequest{}) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if ev.Type == ai.EventTextDelta {
			deltas = append(deltas, ev.Text)
		}
	}
	if len(deltas) != 1 || deltas[0] != "real" {
		t.Errorf("deltas = %v, want only [\"real\"] (the empty delta must not surface)", deltas)
	}
}

func TestStream_EmptyDataLineIgnored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// A blank "data:" line (no payload) must be skipped, not treated as
		// a frame boundary or parsed as JSON.
		_, _ = io.WriteString(w, "data:\n\n")
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
}

func TestStream_BadEventJSONIsFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {not valid json\n\n")
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) || aiErr.Code != ai.ErrCodeUpstream {
		t.Fatalf("err = %v, want ErrCodeUpstream for malformed event JSON", err)
	}
	if !strings.Contains(aiErr.Message, "bad event") {
		t.Errorf("Message = %q, want it to mention the bad event", aiErr.Message)
	}
}

func TestStream_EventTypeFallsBackToSSEEventNameWhenDataOmitsType(t *testing.T) {
	// The "type" field inside data is normally redundant with the SSE
	// "event:" name; when the payload omits it, typ must fall back to the
	// frame's own event name.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_stop", `{}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatalf("Collect: %v, want message_stop recognised via the event: name fallback", err)
	}
}

func TestStream_RefusalAndPauseTurnStopReasons(t *testing.T) {
	cases := []struct {
		wire string
		want string
	}{
		{"refusal", ai.StopReasonRefusal},
		{"pause_turn", ai.StopReasonPauseTurn},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			sseWrite(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+c.wire+`"}}`)
			sseWrite(w, "message_stop", `{"type":"message_stop"}`)
		}))
		var stopReason string
		p := New(Config{BaseURL: srv.URL, APIKey: "k"})
		for ev, err := range p.Stream(context.Background(), ai.ChatRequest{}) {
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			if ev.Type == ai.EventCompleted {
				stopReason = ev.StopReason
			}
		}
		srv.Close()
		if stopReason != c.want {
			t.Errorf("wire stop_reason %q: got StopReason %q, want %q", c.wire, stopReason, c.want)
		}
	}
}

// TestStream_ProviderStateNoArgToolCallCapturesEmptyObjectInput covers the
// providerState-assembly path's own X1 empty-input guard directly (distinct
// from TestStream_ToolCallMissingIDGetsSynthesized, whose tool_use call DOES
// stream an explicit "{}" via input_json_delta): a tool_use block with ZERO
// input_json_delta chunks at all must still capture "input":{} in
// ProviderState.
func TestStream_ProviderStateNoArgToolCallCapturesEmptyObjectInput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"noop"}}`)
		sseWrite(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
		sseWrite(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	var providerState jsontext.Value
	for ev, err := range p.Stream(context.Background(), ai.ChatRequest{}) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if ev.Type == ai.EventCompleted {
			providerState = ev.ProviderState
		}
	}
	if !strings.Contains(string(providerState), `"input":{}`) {
		t.Errorf("providerState = %s, want an explicit empty-object input", providerState)
	}
}

func TestToAIError_AllBranches(t *testing.T) {
	t.Run("ai.Error with canceled ctx is remapped", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		in := &ai.Error{Code: ai.ErrCodeUpstream, Message: "orig", Retryable: true}
		got := toAIError(ctx, in)
		if got.Code != ai.ErrCodeCanceled {
			t.Errorf("Code = %q, want %q", got.Code, ai.ErrCodeCanceled)
		}
	})
	t.Run("ai.Error with live ctx passes through unchanged", func(t *testing.T) {
		in := &ai.Error{Code: ai.ErrCodeQuota, Message: "orig"}
		got := toAIError(context.Background(), in)
		if got != in {
			t.Errorf("got = %+v, want the exact same *ai.Error returned unchanged", got)
		}
	})
	t.Run("bare context.Canceled becomes ErrCodeCanceled", func(t *testing.T) {
		got := toAIError(context.Background(), context.Canceled)
		if got.Code != ai.ErrCodeCanceled || got.Retryable {
			t.Errorf("got = %+v, want ErrCodeCanceled/not retryable", got)
		}
	})
	t.Run("bare context.DeadlineExceeded becomes ErrCodeCanceled", func(t *testing.T) {
		got := toAIError(context.Background(), context.DeadlineExceeded)
		if got.Code != ai.ErrCodeCanceled {
			t.Errorf("got = %+v, want ErrCodeCanceled", got)
		}
	})
	t.Run("unrelated error falls back to retryable upstream", func(t *testing.T) {
		got := toAIError(context.Background(), errors.New("boom"))
		if got.Code != ai.ErrCodeUpstream || !got.Retryable {
			t.Errorf("got = %+v, want ErrCodeUpstream/retryable", got)
		}
	})
}

func TestMergeUsage_HonoursNonZeroCacheFields(t *testing.T) {
	prev := &ai.Usage{}
	next := &ai.Usage{CacheReadTokens: 9, CacheWriteTokens: 3}
	got := mergeUsage(prev, next)
	if got.CacheReadTokens != 9 || got.CacheWriteTokens != 3 {
		t.Errorf("got = %+v, want the newer non-zero cache fields taken", got)
	}
}

func TestMergeUsage_NilNextReturnsPrevUnchanged(t *testing.T) {
	prev := &ai.Usage{InputTokens: 5}
	got := mergeUsage(prev, nil)
	if got != prev {
		t.Errorf("got = %+v, want the exact same prev pointer returned", got)
	}
}

func TestMergeUsage_HonoursNonZeroInputTokens(t *testing.T) {
	prev := &ai.Usage{InputTokens: 1, OutputTokens: 2}
	next := &ai.Usage{InputTokens: 99}
	got := mergeUsage(prev, next)
	if got.InputTokens != 99 {
		t.Errorf("InputTokens = %d, want 99 (newer non-zero value taken)", got.InputTokens)
	}
	if got.OutputTokens != 2 {
		t.Errorf("OutputTokens = %d, want 2 (unchanged: next left it zero)", got.OutputTokens)
	}
}

// TestStream_MidBodyReadFailureIsFatalUpstream deterministically forces a
// non-cancellation read error mid-SSE-stream (via a canned Response.Body
// that errors after its first chunk), covering sc.Err() != nil unrelated to
// context cancellation -- unlike TestStream_CtxCancelMidBodyIsCanceled,
// which is inherently racy about exactly when the read fails relative to
// ctx.Done().
type errAfterReader struct {
	data []byte
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func TestStream_MidBodyReadFailureIsFatalUpstream(t *testing.T) {
	p := New(Config{
		BaseURL: "https://unused.example",
		APIKey:  "k",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := &errAfterReader{
				data: []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"),
				err:  errors.New("boom: connection reset"),
			}
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(body),
			}, nil
		})},
	})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) || aiErr.Code != ai.ErrCodeUpstream {
		t.Fatalf("err = %v, want ErrCodeUpstream from the mid-body read failure", err)
	}
	if !aiErr.Retryable {
		t.Error("a generic transport read failure must be retryable")
	}
}

func TestStream_StructuredEventYieldFalseStopsIteration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"{\"a\":1}"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	req := ai.ChatRequest{ResponseSchema: jsontext.Value(`{}`)}
	var n int
	for ev, err := range p.Stream(context.Background(), req) {
		n++
		if err != nil {
			t.Fatalf("unexpected error event: %+v", ev)
		}
		if ev.Type == ai.EventStructured {
			break
		}
	}
	if n == 0 {
		t.Fatal("expected at least one event")
	}
}

func TestStream_ToolCallEventYieldFalseStopsIteration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"noop"}}`)
		sseWrite(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
		sseWrite(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	var sawToolCall bool
	for ev, err := range p.Stream(context.Background(), ai.ChatRequest{}) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if ev.Type == ai.EventToolCall {
			sawToolCall = true
			break
		}
	}
	if !sawToolCall {
		t.Fatal("expected a tool call event")
	}
}

func TestStream_CustomHeadersSent(t *testing.T) {
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Custom")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k", Headers: map[string]string{"X-Custom": "hello"}})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if gotHeader != "hello" {
		t.Errorf("X-Custom header = %q, want hello", gotHeader)
	}
}

func TestDoRequest_TransportErrorNotCanceledIsRetryableUpstream(t *testing.T) {
	p := New(Config{
		BaseURL: "https://unused.example",
		APIKey:  "k",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("boom: dial failed")
		})},
	})
	_, err := p.doRequest(context.Background(), []byte(`{}`), true)
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) || aiErr.Code != ai.ErrCodeUpstream || !aiErr.Retryable {
		t.Fatalf("err = %v, want ai.Error{Code: ErrCodeUpstream, Retryable: true}", err)
	}
}

func TestDoRequest_InvalidURLFromBaseURL(t *testing.T) {
	// A control character in BaseURL makes http.NewRequestWithContext itself
	// fail (invalid URL), before any network I/O.
	p := New(Config{BaseURL: "http://example.com/\x7f", APIKey: "k"})
	_, err := p.doRequest(context.Background(), []byte(`{}`), true)
	if err == nil {
		t.Fatal("expected an error building the request from an invalid BaseURL")
	}
}

func TestStream_AlreadyCanceledContextYieldsCanceledBeforeRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err := ai.Collect(p.Stream(ctx, ai.ChatRequest{}))
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) || aiErr.Code != ai.ErrCodeCanceled {
		t.Fatalf("err = %v, want ErrCodeCanceled for an already-canceled context", err)
	}
}

func TestHTTPStatusError_EmptyBodyFallsBackToHTTPStatusMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		// deliberately empty body: neither a JSON error nor plain text.
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	_, _, _, err := ai.Collect(p.Stream(context.Background(), ai.ChatRequest{}))
	var aiErr *ai.Error
	if !errors.As(err, &aiErr) {
		t.Fatalf("err = %v, want *ai.Error", err)
	}
	if aiErr.Message != "HTTP 502" {
		t.Errorf("Message = %q, want the HTTP-status fallback \"HTTP 502\"", aiErr.Message)
	}
}

func TestStream_SystemOnlyNoStaticContextStillCached(t *testing.T) {
	var gotBody messagesRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sseWrite(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	req := ai.ChatRequest{System: "You are helpful.", Messages: []ai.Message{{Role: ai.RoleUser, Text: "hi"}}}
	_, _, _, err := ai.Collect(p.Stream(context.Background(), req))
	if err != nil {
		t.Fatal(err)
	}
	if len(gotBody.System) != 1 {
		t.Fatalf("System = %+v", gotBody.System)
	}
	if gotBody.System[0].CacheControl == nil || gotBody.System[0].CacheControl.Type != "ephemeral" {
		t.Errorf("System[0].CacheControl = %+v, want ephemeral even with no static context blocks", gotBody.System[0].CacheControl)
	}
}

// TestBuildMessages_ReplayedToolUseWithMissingInputKeyGetsEmptyObject covers
// the replay path's X1 guard: a ProviderState tool_use block whose "input"
// key is entirely ABSENT (not merely {}) must still replay with an explicit
// empty-object input.
func TestBuildMessages_ReplayedToolUseWithMissingInputKeyGetsEmptyObject(t *testing.T) {
	ps := jsontext.Value(`[{"type":"tool_use","id":"call_1","name":"noop"}]`) // no "input" key at all
	req := ai.ChatRequest{
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "hi"},
			{Role: ai.RoleAssistant, ProviderState: ps},
		},
	}
	msgs := buildMessages(req)
	var assistant *wireMessage
	for i := range msgs {
		if msgs[i].Role == "assistant" {
			assistant = &msgs[i]
		}
	}
	if assistant == nil || len(assistant.Content) != 1 {
		t.Fatalf("assistant content = %+v, want the single replayed tool_use block", assistant)
	}
	if string(assistant.Content[0].Input) != "{}" {
		t.Errorf("Input = %s, want an explicit empty object", assistant.Content[0].Input)
	}
}

// TestBuildMessages_ToolCallWithNilArgumentsGetsEmptyObjectInput covers the
// NON-replay reconstruction path's equivalent guard: an assistant ToolCall
// with nil/empty Arguments (no ProviderState at all) must still render an
// explicit empty-object "input" on the wire.
func TestBuildMessages_ToolCallWithNilArgumentsGetsEmptyObjectInput(t *testing.T) {
	req := ai.ChatRequest{
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "hi"},
			{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "call_1", Name: "noop"}}}, // Arguments left nil
		},
	}
	msgs := buildMessages(req)
	var assistant *wireMessage
	for i := range msgs {
		if msgs[i].Role == "assistant" {
			assistant = &msgs[i]
		}
	}
	if assistant == nil || len(assistant.Content) != 1 || assistant.Content[0].Type != "tool_use" {
		t.Fatalf("assistant content = %+v, want a single tool_use block", assistant)
	}
	if string(assistant.Content[0].Input) != "{}" {
		t.Errorf("Input = %s, want an explicit empty object for nil Arguments", assistant.Content[0].Input)
	}
}

func TestIsToolResultMessage_EmptyContentIsFalse(t *testing.T) {
	if isToolResultMessage(wireMessage{Role: "user"}) {
		t.Error("isToolResultMessage(empty content) = true, want false")
	}
}

// TestRenderDynamic_MultipleBlocksSeparatedByBlankLine covers the
// dyn.Len()>0 separator branch: two or more dynamic blocks must be joined by
// a blank line, not just concatenated.
func TestRenderDynamic_MultipleBlocksSeparatedByBlankLine(t *testing.T) {
	got := renderDynamic([]ai.ContextBlock{
		{Kind: ai.ContextDynamic, Name: "first", Text: "block one"},
		{Kind: ai.ContextDynamic, Name: "second", Text: "block two"},
	})
	if !strings.Contains(got, "block one\n\n# second") {
		t.Errorf("got = %q, want a blank-line separator between dynamic blocks", got)
	}
}
