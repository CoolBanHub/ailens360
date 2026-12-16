package pricing

import (
	"context"
	"math"
	"reflect"
	"testing"
)

func eq(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s: got %v want %v", label, got, want)
	}
}

// catalogWith replaces the seed with a single vendor's price list.
func catalogWith(id string, prices map[string]PricePerMTok) *Catalog {
	c := NewCatalog()
	c.Replace(buildTable(map[string]map[string]PricePerMTok{id: prices}))
	return c
}

func TestCostBreakdownAppliesCacheRates(t *testing.T) {
	c := catalogWith("anthropic", map[string]PricePerMTok{
		"claude-test": {Input: 3.0, Output: 15.0, CacheRead: 0.3, CacheWrite: 3.75},
	})
	// Disjoint inputs: 200k uncached + 800k cache_read + 50k cache_creation, 1M output.
	got := c.Cost("claude-test", TokenUsage{
		Input: 200_000, CachedInput: 800_000, CacheCreation: 50_000, Output: 1_000_000,
	})
	want := 200_000.0/1e6*3.0 + 800_000.0/1e6*0.3 + 50_000.0/1e6*3.75 + 1_000_000.0/1e6*15.0
	eq(t, "claude-test", got, want)
}

func TestCostFallsBackToInputWhenCacheRateMissing(t *testing.T) {
	c := catalogWith("openai", map[string]PricePerMTok{
		"gpt-test": {Input: 2.5, Output: 10.0}, // no cache_read/cache_write
	})
	// 600 uncached + 400 cache_read, 100 output. With no cache_read rate
	// configured, the cached portion bills at the full input rate — so the
	// total input charge equals the full 1000-token prompt at input rate.
	got := c.Cost("gpt-test", TokenUsage{Input: 600, CachedInput: 400, Output: 100})
	want := 1000.0/1e6*2.5 + 100.0/1e6*10.0
	eq(t, "gpt-test", got, want)
}

func TestCostUnknownModelReturnsZero(t *testing.T) {
	c := NewCatalog()
	if c.Cost("does-not-exist-xyz", TokenUsage{Input: 100, Output: 100}) != 0 {
		t.Fatal("unknown model should cost 0")
	}
}

func TestCatalogLookupLongestPrefix(t *testing.T) {
	c := catalogWith("openai", map[string]PricePerMTok{
		"gpt-4o":         {Input: 2.5, Output: 10},
		"gpt-4o-mini":    {Input: 0.15, Output: 0.6},
		"gpt-4o-2024-08": {Input: 2.5, Output: 10},
	})
	// "gpt-4o-mini-2024-07-18" should prefer "gpt-4o-mini" over "gpt-4o".
	p, ok := c.lookup("", "gpt-4o-mini-2024-07-18")
	if !ok || p.Input != 0.15 {
		t.Fatalf("got %+v ok=%v", p, ok)
	}
}

func TestCatalogLookupStripsVendorPrefixFromRelays(t *testing.T) {
	c := catalogWith("openai", map[string]PricePerMTok{
		"gpt-4o":      {Input: 2.5, Output: 10},
		"gpt-4o-mini": {Input: 0.15, Output: 0.6},
	})
	// Relays pass "openai/<id>"; both the exact and the dated form must
	// price as the bare id.
	for _, m := range []string{"openai/gpt-4o-mini", "openai/gpt-4o-mini-2024-07-18"} {
		p, ok := c.lookup("", m)
		if !ok || p.Input != 0.15 {
			t.Fatalf("%s: got %+v ok=%v", m, p, ok)
		}
	}
}

func TestCatalogBareNameNeverTakesASiblingsPrice(t *testing.T) {
	c := catalogWith("openai", map[string]PricePerMTok{
		"gpt-5-nano":  {Input: 0.05, Output: 0.4},
		"gpt-4o-mini": {Input: 0.15, Output: 0.6},
		// Snapshots of gpt-4o: the bare name is not listed itself.
		"gpt-4o-2024-08-06": {Input: 2, Output: 8},
		"gpt-4o-2024-11-20": {Input: 2.5, Output: 10},
	})
	if p, ok := c.lookup("", "gpt-5"); ok {
		t.Fatalf("gpt-5 must not be priced as gpt-5-nano: %+v", p)
	}
	if p, ok := c.lookup("", "gpt-4o-m"); ok {
		t.Fatalf("gpt-4o-m must not be priced as gpt-4o-mini: %+v", p)
	}
	// The bare name resolves to the latest dated snapshot.
	p, ok := c.lookup("", "gpt-4o")
	if !ok || p.Input != 2.5 {
		t.Fatalf("got %+v ok=%v", p, ok)
	}
}

func TestCatalogHostMatchIgnoresSchemePortAndCase(t *testing.T) {
	c := catalogWith("openai", map[string]PricePerMTok{"gpt-4o": {Input: 2.5, Output: 10}})
	if p, ok := c.lookup("HTTPS://API.OpenAI.com:443/v1/chat/completions", "gpt-4o"); !ok || p.Input != 2.5 {
		t.Fatalf("got %+v ok=%v", p, ok)
	}
}

func TestTieredPricingAppliesAboveThreshold(t *testing.T) {
	// claude-opus-style: base 5/25, above 200k tier 10/37.5 with separate
	// cache rates. Verify both bands resolve correctly.
	c := catalogWith("anthropic", map[string]PricePerMTok{
		"opus-test": {
			Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25,
			Tiers: []TierRate{{
				Input: 10, Output: 37.5, CacheRead: 1, CacheWrite: 12.5,
				Threshold: TierThreshold{Type: "context", Size: 200000},
			}},
		},
	})

	// Below threshold: base rates.
	got := c.Cost("opus-test", TokenUsage{Input: 150_000, Output: 1000, ContextTokens: 150_000})
	want := 150_000.0/1e6*5 + 1000.0/1e6*25
	eq(t, "below tier", got, want)

	// Above threshold: tier rates.
	got = c.Cost("opus-test", TokenUsage{Input: 250_000, Output: 1000, ContextTokens: 250_000})
	want = 250_000.0/1e6*10 + 1000.0/1e6*37.5
	eq(t, "above tier", got, want)

	// At exactly threshold (==, not >): still base rates.
	got = c.Cost("opus-test", TokenUsage{Input: 200_000, Output: 1000, ContextTokens: 200_000})
	want = 200_000.0/1e6*5 + 1000.0/1e6*25
	eq(t, "at tier boundary", got, want)
}

func TestTieredPricingPicksHighestMatchingThreshold(t *testing.T) {
	// Multiple tier bands; verify the largest matching threshold wins.
	c := catalogWith("anthropic", map[string]PricePerMTok{
		"multi": {
			Input: 1, Output: 2,
			Tiers: []TierRate{
				{Input: 2, Output: 4, Threshold: TierThreshold{Type: "context", Size: 100_000}},
				{Input: 4, Output: 8, Threshold: TierThreshold{Type: "context", Size: 500_000}},
			},
		},
	})
	got := c.Cost("multi", TokenUsage{Input: 600_000, Output: 1000, ContextTokens: 600_000})
	want := 600_000.0/1e6*4 + 1000.0/1e6*8 // 500k tier
	eq(t, "highest matching tier wins", got, want)
}

func TestTieredPricingTierMissingCacheKeepsBaseRate(t *testing.T) {
	// Common shape from models.dev: the tier re-states input/output but
	// omits cache_read. We must KEEP the base cache_read instead of treating
	// the tier's 0 as "free".
	c := catalogWith("openai", map[string]PricePerMTok{
		"gpt5-test": {
			Input: 2.5, Output: 15, CacheRead: 0.25,
			Tiers: []TierRate{{
				Input: 5, Output: 22.5, // no cache_read on tier
				Threshold: TierThreshold{Type: "context", Size: 272_000},
			}},
		},
	})
	// 200k uncached + 100k cache_read, total 300k context crosses the tier
	// threshold (272k). Uncached bills at the tier input rate; cached bills
	// at the base cache_read rate (the tier omitted it); output at tier.
	got := c.Cost("gpt5-test", TokenUsage{
		Input: 200_000, CachedInput: 100_000, Output: 1000, ContextTokens: 300_000,
	})
	want := 200_000.0/1e6*5 + 100_000.0/1e6*0.25 + 1000.0/1e6*22.5
	eq(t, "tier preserves base cache_read", got, want)
}

func TestParseModelsDevPicksUpTiers(t *testing.T) {
	raw := []byte(`{"anthropic":{"models":{"opus":{"cost":{
		"input":5,"output":25,"cache_read":0.5,"cache_write":6.25,
		"tiers":[{"input":10,"output":37.5,"cache_read":1,"cache_write":12.5,
			"tier":{"type":"context","size":200000}}],
		"context_over_200k":{"input":10,"output":37.5}
	}}}}}`)
	table, err := ParseModelsDev(raw)
	if err != nil {
		t.Fatal(err)
	}
	p := table.Providers["anthropic"]["opus"]
	if len(p.Tiers) != 1 {
		t.Fatalf("tiers: %+v", p.Tiers)
	}
	if p.Tiers[0].Threshold.Size != 200_000 || p.Tiers[0].Input != 10 {
		t.Fatalf("tier: %+v", p.Tiers[0])
	}
}

func TestParseModelsDevKeepsOnlyFirstPartyVendors(t *testing.T) {
	raw := []byte(`{
		"anthropic": {"models": {
			"claude-test": {"cost": {"input": 3, "output": 15, "cache_read": 0.3, "cache_write": 3.75}}
		}},
		"openai": {"models": {
			"gpt-test": {"cost": {"input": 2.5, "output": 10, "cache_read": 1.25}},
			"free-model": {"cost": {"input": 0, "output": 0}}
		}},
		"openrouter": {"models": {
			"claude-test": {"cost": {"input": 1, "output": 1}}
		}}
	}`)
	table, err := ParseModelsDev(raw)
	if err != nil {
		t.Fatal(err)
	}
	// The aggregator is dropped, and with it its price for Anthropic's model.
	if _, ok := table.Providers["openrouter"]; ok {
		t.Fatalf("aggregator must not be loaded: %+v", table.Providers)
	}
	if len(table.Providers["openai"]) != 1 {
		t.Fatalf("free-model should be skipped: %+v", table.Providers["openai"])
	}
	p := table.Providers["anthropic"]["claude-test"]
	if p.CacheWrite != 3.75 || p.Input != 3 {
		t.Fatalf("claude-test: %+v", p)
	}
	if p := table.Providers["openai"]["gpt-test"]; p.CacheRead != 1.25 {
		t.Fatalf("gpt-test: %+v", p)
	}
	if table.Size() != 2 {
		t.Fatalf("size = %d", table.Size())
	}
}

// Two vendors list the same model at different prices. Both survive, and the
// request's upstream host decides which one applies.
func TestSameModelKeepsOnePricePerVendor(t *testing.T) {
	raw := []byte(`{
		"alibaba-cn": {"models": {"qwen3.5-plus": {"cost": {"input": 0.115, "output": 0.688}}}},
		"alibaba": {"models": {"qwen3.5-plus": {"cost": {"input": 0.4, "output": 2.4}}}}
	}`)
	table, err := ParseModelsDev(raw)
	if err != nil {
		t.Fatal(err)
	}
	c := NewCatalog()
	c.Replace(table)

	eq(t, "cn host", c.CostAt("https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions", "qwen3.5-plus", TokenUsage{Input: 1e6}), 0.115)
	eq(t, "intl host", c.CostAt("https://dashscope-intl.aliyuncs.com/compatible-mode/v1/chat/completions", "qwen3.5-plus", TokenUsage{Input: 1e6}), 0.4)
	// Through a relay the maker's list applies: the configured region by
	// default, whichever list exists otherwise.
	eq(t, "relay, region cn", c.CostAt("https://relay.example.com/v1/chat/completions", "qwen3.5-plus", TokenUsage{Input: 1e6}), 0.115)
	eq(t, "no url", c.Cost("qwen3.5-plus", TokenUsage{Input: 1e6}), 0.115)
	c.SetRegion(RegionIntl)
	eq(t, "relay, region intl", c.Cost("qwen3.5-plus", TokenUsage{Input: 1e6}), 0.4)
}

func TestMarketplaceContributesOnlyItsOwnModelsToMakerIndex(t *testing.T) {
	// Alibaba Model Studio resells Kimi; only Qwen is its own.
	raw := []byte(`{
		"alibaba-cn": {"models": {
			"qwen3.7-plus": {"cost": {"input": 1, "output": 3}},
			"kimi-k3": {"cost": {"input": 9, "output": 9}}
		}},
		"moonshotai-cn": {"models": {"kimi-k3": {"cost": {"input": 2, "output": 14}}}}
	}`)
	table, err := ParseModelsDev(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := table.Makers[RegionCN]["kimi-k3"]; got != "moonshotai-cn" {
		t.Fatalf("maker of kimi-k3 = %q, want moonshotai-cn", got)
	}
	if got := table.Makers[RegionCN]["qwen3.7-plus"]; got != "alibaba-cn" {
		t.Fatalf("maker of qwen3.7-plus = %q, want alibaba-cn", got)
	}
	c := NewCatalog()
	c.Replace(table)
	// Sent to Alibaba, the request is billed on Alibaba's list — resold or not.
	eq(t, "alibaba host", c.CostAt("https://dashscope.aliyuncs.com/x", "kimi-k3", TokenUsage{Input: 1e6}), 9)
	// Anywhere else, the maker's own price applies.
	eq(t, "relay", c.Cost("kimi-k3", TokenUsage{Input: 1e6}), 2)
}

func TestMakerFallbackCrossesRegionWhenOnlyOneListExists(t *testing.T) {
	c := catalogWith("deepseek", map[string]PricePerMTok{"deepseek-v4-pro": {Input: 0.66, Output: 1.98}})
	// deepseek is filed under cn; an intl deployment still gets its only list.
	c.SetRegion(RegionIntl)
	eq(t, "intl region", c.Cost("deepseek-v4-pro", TokenUsage{Input: 1e6}), 0.66)
	// ...and a vendor host match does not depend on the region at all.
	eq(t, "vendor host", c.CostAt("https://api.deepseek.com/chat/completions", "deepseek-v4-pro", TokenUsage{Input: 1e6}), 0.66)
}

func TestCacheRoundTripPreservesTable(t *testing.T) {
	raw := []byte(`{
		"alibaba-cn": {"models": {
			"qwen3.7-plus": {"cost": {"input": 1, "output": 3}},
			"kimi-k3": {"cost": {"input": 9, "output": 9, "tiers": [
				{"input": 2, "output": 4, "tier": {"type": "context", "size": 128000}}]}}
		}},
		"moonshotai-cn": {"models": {"kimi-k3": {"cost": {"input": 2, "output": 14}}}},
		"volcengine": {"models": {"doubao-seed-2-2-turbo-261215": {"cost": {"input": 0.45, "output": 2.24}}}}
	}`)
	first, err := ParseModelsDev(raw)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := marshalCache(first)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ParseModelsDev(blob)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("round trip changed the table:\nfirst  %+v\nsecond %+v", first, second)
	}
}

// stubSource feeds canned data; verifies Refresher.Start performs the initial
// load synchronously and swaps the table.
type stubSource struct {
	table *Table
	err   error
}

func (s *stubSource) Fetch(_ context.Context) (*Table, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.table, nil
}

func TestRefresherStartLoadsInitialTable(t *testing.T) {
	cat := NewCatalog()
	beforeSeed, _ := cat.lookup("", "gpt-4o")
	if beforeSeed.Input == 0 {
		t.Fatal("seed table missing gpt-4o")
	}
	r := &Refresher{
		Catalog: cat,
		Source: &stubSource{table: buildTable(map[string]map[string]PricePerMTok{
			"openai": {"only-model": {Input: 1, Output: 2}},
		})},
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer r.Stop()
	p, ok := cat.lookup("", "only-model")
	if !ok || p.Input != 1 {
		t.Fatalf("expected swap; got %+v ok=%v size=%d", p, ok, cat.Size())
	}
	// seed prices are gone — Replace swaps the whole table.
	if _, ok := cat.lookup("", "gpt-4o"); ok {
		t.Fatal("expected gpt-4o to be gone after upstream load (atomic swap, not merge)")
	}
}
