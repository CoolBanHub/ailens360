package collector

import (
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/CoolBanHub/ailens360/internal/pricing"
	"github.com/CoolBanHub/ailens360/internal/proxy/stream"
	"github.com/CoolBanHub/ailens360/internal/tokenizer"
)

func TestTransformerCarriesBodyKeysAndEstimatesOutputTokens(t *testing.T) {
	tx := NewTransformer(slog.Default(), pricing.NewCatalog(), tokenizer.New())
	ev := &stream.Event{
		TraceID:          "tr_1",
		Model:            "gpt-4o-mini",
		ProjectID:        "prj_1",
		Status:           "success",
		StatusCode:       200,
		ResponseText:     "hello world from the model",
		RequestBodyKey:   "prj_1/202605/tr_1/request.json",
		RequestBodySize:  123,
		ResponseBodyKey:  "prj_1/202605/tr_1/response.bin",
		ResponseBodySize: 456,
		Timeline: stream.Timeline{
			RequestIn:   time.Now(),
			ResponseOut: time.Now().Add(50 * time.Millisecond),
		},
	}

	tr := tx.Transform(ev)

	if tr.ID != "tr_1" {
		t.Errorf("ID = %q", tr.ID)
	}
	if tr.RequestBodyKey != "prj_1/202605/tr_1/request.json" || tr.RequestBodySize != 123 {
		t.Errorf("request body key/size mismatch: %q/%d", tr.RequestBodyKey, tr.RequestBodySize)
	}
	if tr.ResponseBodyKey != "prj_1/202605/tr_1/response.bin" || tr.ResponseBodySize != 456 {
		t.Errorf("response body key/size mismatch: %q/%d", tr.ResponseBodyKey, tr.ResponseBodySize)
	}
	if tr.OutputTokens == 0 {
		t.Error("expected estimated output tokens > 0 when usage missing")
	}
	if !tr.TokensEstimated {
		t.Error("expected TokensEstimated=true after fallback")
	}
	if tr.LatencyMs <= 0 {
		t.Errorf("latency_ms = %d", tr.LatencyMs)
	}
}

func TestTransformerCarriesSpanTreeFields(t *testing.T) {
	tx := NewTransformer(slog.Default(), pricing.NewCatalog(), tokenizer.New())
	ev := &stream.Event{
		TraceID:      "tr_span",
		LogicTraceID: "task_123",
		Model:        "gpt-4o-mini",
		ProjectID:    "prj_1",
		Status:       "success",
		ParentSpanID: "sp_worker_1",
		SpanKind:     "llm",
		SpanName:     "worker.llm",
		AgentID:      "mtunion.worker",
		AgentName:    "worker",
		AgentRole:    "main",
		AgentPath:    "/main/worker",
		Timeline:     stream.Timeline{RequestIn: time.Now(), ResponseOut: time.Now().Add(time.Millisecond)},
	}

	tr := tx.Transform(ev)
	if tr.ParentSpanID != "sp_worker_1" || tr.SpanKind != "llm" || tr.SpanName != "worker.llm" {
		t.Fatalf("span fields = %q/%q/%q", tr.ParentSpanID, tr.SpanKind, tr.SpanName)
	}
	if tr.AgentName != "worker" || tr.AgentRole != "main" || tr.AgentPath != "/main/worker" {
		t.Fatalf("agent fields = %+v", tr)
	}
}

func TestTransformerDefaultsToLegacyLLMSpan(t *testing.T) {
	tx := NewTransformer(slog.Default(), pricing.NewCatalog(), tokenizer.New())
	ev := &stream.Event{
		TraceID:   "tr_legacy",
		Model:     "gpt-4o-mini",
		ProjectID: "prj_1",
		Status:    "success",
		Timeline:  stream.Timeline{RequestIn: time.Now(), ResponseOut: time.Now()},
	}
	tr := tx.Transform(ev)
	if tr.SpanKind != "llm" || tr.SpanName != "llm" {
		t.Fatalf("legacy defaults = %q/%q", tr.SpanKind, tr.SpanName)
	}
	if tr.TraceID != "tr_legacy" {
		t.Fatalf("logic trace = %q", tr.TraceID)
	}
}

func TestTransformerPricesByUpstreamHost(t *testing.T) {
	// Alibaba Model Studio resells Kimi at its own price; Moonshot's list is
	// the maker's. The same model name must be billed differently depending
	// on where the request actually went.
	table, err := pricing.ParseModelsDev([]byte(`{
		"alibaba-cn": {"models": {"kimi-k3": {"cost": {"input": 9, "output": 9}}}},
		"moonshotai-cn": {"models": {"kimi-k3": {"cost": {"input": 2, "output": 14}}}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	cat := pricing.NewCatalog()
	cat.Replace(table)
	tx := NewTransformer(slog.Default(), cat, tokenizer.New())

	run := func(upstream string) float64 {
		ev := &stream.Event{
			TraceID:      "tr_cost",
			Model:        "kimi-k3",
			ProjectID:    "prj_1",
			Status:       "success",
			InputTokens:  1_000_000,
			OutputTokens: 1_000_000,
			RequestPath:  upstream,
			Timeline:     stream.Timeline{RequestIn: time.Now(), ResponseOut: time.Now()},
		}
		return tx.Transform(ev).CostUSD
	}
	check := func(label, upstream string, want float64) {
		t.Helper()
		if got := run(upstream); math.Abs(got-want) > 1e-9 {
			t.Fatalf("%s: cost = %v want %v", label, got, want)
		}
	}
	check("moonshot host", "https://api.moonshot.cn/v1/chat/completions", 2+14)
	check("alibaba host", "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions", 9+9)
	// No upstream URL (SDK-reported span) or an unrecognized host (relay):
	// the maker's own list price.
	check("no url", "", 2+14)
	check("relay", "https://relay.example.com/v1/chat/completions", 2+14)
}
