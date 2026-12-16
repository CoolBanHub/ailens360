// Package pricing keeps the per-model USD price catalog. Prices are normally
// loaded from models.dev (see source.go + refresher.go); the seed table here
// is the fallback used before the first refresh succeeds.
package pricing

import (
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
)

// Region names the two official price lists a vendor may publish: its
// mainland-China one and its international one. models.dev files them as
// separate providers (alibaba-cn / alibaba, zhipuai / zai, …); a vendor with a
// single list is filed under whichever side that list is.
type Region string

const (
	RegionCN   Region = "cn"
	RegionIntl Region = "intl"
)

// vendor describes a first-party models.dev provider.
type vendor struct {
	region Region
	// hosts are the vendor's official API hosts. A request sent to one is
	// billed on that vendor's price list, whatever model it asks for there.
	hosts []string
	// own limits a platform that also resells other vendors' models to the
	// model-id prefixes it makes itself. Empty means everything it lists is
	// its own.
	own []string
}

// firstParty is the allow-list of models.dev providers whose prices are the
// vendor's own list prices. Everything else models.dev carries — aggregators
// (OpenRouter, SiliconFlow), clouds (Bedrock, Vertex, Azure), subscription
// plans (*-coding-plan, *-token-plan) — is skipped when the catalog is
// loaded. To price another vendor, add it here; nothing else needs to change.
var firstParty = map[string]vendor{
	"openai":        {region: RegionIntl, hosts: []string{"api.openai.com"}},
	"anthropic":     {region: RegionIntl, hosts: []string{"api.anthropic.com"}},
	"google":        {region: RegionIntl, hosts: []string{"generativelanguage.googleapis.com"}},
	"xai":           {region: RegionIntl, hosts: []string{"api.x.ai"}},
	"mistral":       {region: RegionIntl, hosts: []string{"api.mistral.ai"}, own: []string{"codestral", "magistral", "ministral", "mistral", "voxtral"}},
	"cohere":        {region: RegionIntl, hosts: []string{"api.cohere.ai", "api.cohere.com"}},
	"perplexity":    {region: RegionIntl, hosts: []string{"api.perplexity.ai"}},
	"meta":          {region: RegionIntl, hosts: []string{"api.meta.ai"}},
	"inception":     {region: RegionIntl, hosts: []string{"api.inceptionlabs.ai"}},
	"deepseek":      {region: RegionCN, hosts: []string{"api.deepseek.com"}},
	"alibaba-cn":    {region: RegionCN, hosts: []string{"dashscope.aliyuncs.com"}, own: []string{"qwen"}},
	"alibaba":       {region: RegionIntl, hosts: []string{"dashscope-intl.aliyuncs.com"}, own: []string{"qwen"}},
	"moonshotai-cn": {region: RegionCN, hosts: []string{"api.moonshot.cn"}},
	"moonshotai":    {region: RegionIntl, hosts: []string{"api.moonshot.ai"}},
	"minimax-cn":    {region: RegionCN, hosts: []string{"api.minimax.cn"}, own: []string{"minimax"}},
	"minimax":       {region: RegionIntl, hosts: []string{"api.minimax.io"}, own: []string{"minimax"}},
	"zhipuai":       {region: RegionCN, hosts: []string{"open.bigmodel.cn"}},
	"zai":           {region: RegionIntl, hosts: []string{"api.z.ai"}},
	"volcengine":    {region: RegionCN, hosts: []string{"ark.cn-beijing.volces.com"}, own: []string{"doubao"}},
	"byteplus":      {region: RegionIntl, hosts: []string{"ark.ap-southeast.bytepluses.com"}, own: []string{"dola", "seed"}},
	"stepfun":       {region: RegionCN, hosts: []string{"api.stepfun.com"}},
	"stepfun-ai":    {region: RegionIntl, hosts: []string{"api.stepfun.ai"}},
	"xiaomi":        {region: RegionCN, hosts: []string{"api.xiaomimimo.com"}},
	"bailing":       {region: RegionCN, hosts: []string{"api.ant-ling.com"}},
	"longcat":       {region: RegionCN, hosts: []string{"api.longcat.chat"}},
}

// officialHosts maps an official API host to its vendor.
var officialHosts = func() map[string]string {
	m := make(map[string]string)
	for id, v := range firstParty {
		for _, h := range v.hosts {
			m[h] = id
		}
	}
	return m
}()

// makes reports whether the vendor makes the model itself, as opposed to
// reselling it on its platform.
func (v vendor) makes(modelID string) bool {
	if len(v.own) == 0 {
		return true
	}
	modelID = strings.ToLower(modelID)
	for _, p := range v.own {
		if strings.HasPrefix(modelID, p) {
			return true
		}
	}
	return false
}

// PricePerMTok holds USD price per 1M tokens. Zero values mean "not priced
// separately" — callers should fall back to Input for missing CacheRead and
// to Input for missing CacheWrite (Anthropic-style providers fill both;
// OpenAI/Gemini usually only have CacheRead).
//
// Tiers carries context-size–based overrides (long-context surcharges, e.g.
// Anthropic Opus and GPT-5 above 200k tokens). When the request's context
// exceeds a tier's Threshold, that tier's prices replace the base prices for
// every billed field that the tier sets non-zero. Use Effective() to resolve.
type PricePerMTok struct {
	Input      float64    `json:"input"`
	Output     float64    `json:"output"`
	CacheRead  float64    `json:"cache_read,omitempty"`
	CacheWrite float64    `json:"cache_write,omitempty"`
	Tiers      []TierRate `json:"tiers,omitempty"`
}

// TierRate is a price override that kicks in when the request's context size
// exceeds Threshold.Size. We only handle "context" tiers — that is the only
// type in the upstream catalog today (models.dev), but we ignore unknown types
// gracefully so future tier kinds don't crash billing.
type TierRate struct {
	Input      float64       `json:"input"`
	Output     float64       `json:"output"`
	CacheRead  float64       `json:"cache_read,omitempty"`
	CacheWrite float64       `json:"cache_write,omitempty"`
	Threshold  TierThreshold `json:"tier"`
}

type TierThreshold struct {
	Type string `json:"type"` // "context"
	Size int    `json:"size"` // # of tokens above which this tier applies
}

// Effective returns the price that applies for the given context size. When
// no tier matches, the base prices are returned unchanged. When multiple
// tiers match (request size > multiple thresholds), the one with the largest
// Threshold.Size wins — that mirrors the upstream semantics where each tier
// represents a band ceiling and only the highest band the request crosses
// dictates the rate.
//
// Each field of the chosen tier overrides the corresponding base field only
// when the tier sets it non-zero — this matches what models.dev emits: tiers
// often re-state input/output but omit cache_read/cache_write, in which case
// we want to keep the base discount rates rather than treat them as 0.
func (p PricePerMTok) Effective(contextSize int) PricePerMTok {
	base := p
	base.Tiers = nil
	var picked *TierRate
	for i := range p.Tiers {
		t := &p.Tiers[i]
		if t.Threshold.Type != "" && t.Threshold.Type != "context" {
			continue
		}
		if contextSize > t.Threshold.Size {
			if picked == nil || t.Threshold.Size > picked.Threshold.Size {
				picked = t
			}
		}
	}
	if picked == nil {
		return base
	}
	if picked.Input > 0 {
		base.Input = picked.Input
	}
	if picked.Output > 0 {
		base.Output = picked.Output
	}
	if picked.CacheRead > 0 {
		base.CacheRead = picked.CacheRead
	}
	if picked.CacheWrite > 0 {
		base.CacheWrite = picked.CacheWrite
	}
	return base
}

// TokenUsage is the breakdown the pipeline hands to Cost(). All fields are
// disjoint categories — no overlap, no subtraction needed downstream:
//
//   - Input         = uncached prompt tokens (billed at the input rate)
//   - CachedInput   = cache-read tokens (billed at the cache_read rate)
//   - CacheCreation = cache-write tokens (billed at the cache_write rate; Anthropic only)
//   - Output        = completion tokens
//
// The stream parsers normalize upstream usage payloads to this shape regardless
// of provider — OpenAI/Gemini parsers subtract cached tokens from prompt_tokens
// before populating Input, so Input always carries "uncached only" semantics.
//
// ContextTokens optionally overrides the prompt-side context size used for
// tier resolution. When 0, the resolver uses Input + CachedInput + CacheCreation.
type TokenUsage struct {
	Input         int
	Output        int
	CachedInput   int
	CacheCreation int
	ContextTokens int
}

// Table is one immutable snapshot of the price catalog.
//
//   - Providers maps a first-party vendor to the price list it publishes for
//     its own platform: model id → price. A model sold by several vendors
//     keeps one entry per vendor.
//   - Makers maps, per region, a model id to the vendor that makes it. This
//     is the index used when a request did not go to a vendor's official
//     endpoint, so it only holds models the vendor makes itself — not the
//     ones its platform resells.
type Table struct {
	Providers map[string]map[string]PricePerMTok
	Makers    map[Region]map[string]string
}

// Size returns the number of priced vendor/model pairs.
func (t *Table) Size() int {
	n := 0
	for _, models := range t.Providers {
		n += len(models)
	}
	return n
}

// buildTable derives the maker index for prices keyed by first-party vendor.
// Vendors absent from firstParty are treated as international makers of
// everything they list. Providers are visited in id order so a model id two of
// them claim in the same region always resolves to the same one.
func buildTable(prices map[string]map[string]PricePerMTok) *Table {
	t := &Table{
		Providers: prices,
		Makers:    map[Region]map[string]string{RegionCN: {}, RegionIntl: {}},
	}
	for _, id := range slices.Sorted(maps.Keys(prices)) {
		v, ok := firstParty[id]
		if !ok {
			v = vendor{region: RegionIntl}
		}
		for mid := range prices[id] {
			if _, taken := t.Makers[v.region][mid]; !taken && v.makes(mid) {
				t.Makers[v.region][mid] = id
			}
		}
	}
	return t
}

// Catalog is the read side of the price table. Reads are lock-free via an
// atomic pointer swap; the refresher replaces the table whole when it loads
// new data. Unknown models return cost 0 — they do NOT crash the request.
type Catalog struct {
	// table is *Table. Always non-nil after construction.
	table atomic.Pointer[Table]
	// region is the list used for requests that did not hit a vendor's
	// official host. See SetRegion.
	region atomic.Pointer[Region]
}

// NewCatalog returns a catalog pre-loaded with the minimal seed prices. It is
// safe to use directly (in tests, or before the first refresher fetch).
func NewCatalog() *Catalog {
	c := &Catalog{}
	c.Replace(seedTable())
	c.SetRegion(RegionCN)
	return c
}

// SetRegion selects the official price list used for requests whose model
// maker publishes both a mainland-China and an international one — see
// CostAt. Anything but RegionIntl means RegionCN.
func (c *Catalog) SetRegion(r Region) {
	if r != RegionIntl {
		r = RegionCN
	}
	c.region.Store(&r)
}

// Replace swaps the entire price table atomically. The refresher calls this
// after fetching from models.dev. Callers must not mutate the table afterwards.
func (c *Catalog) Replace(t *Table) {
	if t == nil {
		t = &Table{}
	}
	c.table.Store(t)
}

// Size returns the number of priced vendor/model pairs — useful for logging
// post-refresh.
func (c *Catalog) Size() int {
	if t := c.table.Load(); t != nil {
		return t.Size()
	}
	return 0
}

// Cost returns the USD cost of a request to model. The four token categories
// on TokenUsage are disjoint and each multiplies its own rate — no subtraction,
// no provider branching:
//
//	billed = Input         * input
//	       + CachedInput   * cache_read     (falls back to input rate when unpriced)
//	       + CacheCreation * cache_write    (falls back to input rate when unpriced)
//	       + Output        * output
//
// Unknown models return 0. Without the request's upstream URL the model
// maker's official price is used; pass the URL to CostAt when it is known.
func (c *Catalog) Cost(model string, u TokenUsage) float64 {
	return c.CostAt("", model, u)
}

// CostAt is Cost with the request's upstream URL — the absolute URL the
// request was sent to, "" when unknown. It decides which official price list
// applies:
//
//  1. The request hit a vendor's official API host → that vendor's list. It
//     is what that platform charges, including for models it only resells.
//  2. Otherwise — a relay, an unrecognized host, or a model the vendor does
//     not list — the maker's own list: the configured region's (SetRegion)
//     when the vendor publishes both a China and an international one, else
//     whichever it has.
func (c *Catalog) CostAt(requestURL, model string, u TokenUsage) float64 {
	if model == "" {
		return 0
	}
	raw, ok := c.lookup(requestURL, model)
	if !ok {
		return 0
	}
	p := raw.Effective(resolveContextSize(u))
	cacheReadRate := p.CacheRead
	if cacheReadRate == 0 {
		cacheReadRate = p.Input
	}
	cacheWriteRate := p.CacheWrite
	if cacheWriteRate == 0 {
		cacheWriteRate = p.Input
	}
	return float64(u.Input)/1e6*p.Input +
		float64(u.CachedInput)/1e6*cacheReadRate +
		float64(u.CacheCreation)/1e6*cacheWriteRate +
		float64(u.Output)/1e6*p.Output
}

// resolveContextSize returns the prompt-side context size used for tier
// matching. Because TokenUsage carries disjoint categories (Input is uncached
// only, CachedInput and CacheCreation are tracked separately), the prompt
// size is just their sum — same formula for every provider.
func resolveContextSize(u TokenUsage) int {
	if u.ContextTokens > 0 {
		return u.ContextTokens
	}
	return u.Input + u.CachedInput + u.CacheCreation
}

// LegacyCost preserves the pre-breakdown signature. New callers should use
// Cost; this stays for code paths that haven't yet been threaded with the
// full breakdown.
func (c *Catalog) LegacyCost(model string, input, output int) float64 {
	return c.Cost(model, TokenUsage{Input: input, Output: output})
}

// lookup resolves the price for model in the resolution order documented on
// CostAt. requestURL may be empty.
func (c *Catalog) lookup(requestURL, model string) (PricePerMTok, bool) {
	t := c.table.Load()
	if t == nil {
		return PricePerMTok{}, false
	}
	if v, ok := officialHosts[hostOf(requestURL)]; ok {
		if _, p, ok := matchKey(t.Providers[v], model); ok {
			return p, true
		}
	}
	preferred, other := RegionCN, RegionIntl
	if r := c.region.Load(); r != nil && *r == RegionIntl {
		preferred, other = RegionIntl, RegionCN
	}
	for _, region := range []Region{preferred, other} {
		if id, v, ok := matchKey(t.Makers[region], model); ok {
			return t.Providers[v][id], true
		}
	}
	return PricePerMTok{}, false
}

// dateSuffix matches what vendors append to a dated snapshot:
// -YYYY-MM-DD, -YYYYMMDD or -YYMM.
var dateSuffix = regexp.MustCompile(`^-(?:\d{4}-\d{2}-\d{2}|\d{4,8})$`)

// matchKey finds the entry that prices the requested model name within one
// vendor's price list m (the maker index is searched the same way; its values
// are vendor ids). Matching order, stopping at the first hit:
//
//   - the exact id;
//   - the longest listed id the request extends — a dated snapshot such as
//     gpt-4o-mini-2024-07-18 prices as gpt-4o-mini;
//   - when the list only carries dated snapshots of the bare name, the latest
//     of those.
//
// Each step is also tried without a leading vendor segment, which is how
// relays pass the id (openai/gpt-4o). The fuzzy steps never cross into a
// differently named sibling: gpt-5 must not pick up gpt-5-nano's price.
func matchKey[V any](m map[string]V, model string) (string, V, bool) {
	var zero V
	names := []string{model}
	if i := strings.LastIndexByte(model, '/'); i >= 0 && i < len(model)-1 {
		names = append(names, model[i+1:])
	}
	for _, name := range names {
		if v, ok := m[name]; ok {
			return name, v, true
		}
	}
	for _, name := range names {
		// Two listed ids of equal length cannot both be prefixes of the same
		// name, so the longest one is a unique winner.
		best := ""
		for k := range m {
			if len(k) > len(best) && strings.HasPrefix(name, k) {
				best = k
			}
		}
		if best != "" {
			return best, m[best], true
		}
	}
	for _, name := range names {
		best := ""
		for k := range m {
			if strings.HasPrefix(k, name) && dateSuffix.MatchString(k[len(name):]) &&
				(len(k) > len(best) || (len(k) == len(best) && k > best)) {
				// Longer wins; among equals the greatest is the latest date.
				best = k
			}
		}
		if best != "" {
			return best, m[best], true
		}
	}
	return "", zero, false
}

// hostOf returns the lowercase host of an absolute upstream URL, or "".
func hostOf(requestURL string) string {
	if requestURL == "" {
		return ""
	}
	u, err := url.Parse(requestURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// seedTable is the fallback used before the refresher succeeds. Keep it small
// — it only needs to cover the most common models so dev/test environments
// without network access still get plausible costs.
func seedTable() *Table {
	return buildTable(map[string]map[string]PricePerMTok{
		"openai": {
			"gpt-5":       {Input: 2.50, Output: 10.00},
			"gpt-4o":      {Input: 2.50, Output: 10.00},
			"gpt-4o-mini": {Input: 0.15, Output: 0.60},
		},
		"anthropic": {
			"claude-3-5-sonnet": {Input: 3.00, Output: 15.00, CacheRead: 0.30, CacheWrite: 3.75},
			"claude-3-5-haiku":  {Input: 0.80, Output: 4.00, CacheRead: 0.08, CacheWrite: 1.00},
			"claude-3-opus":     {Input: 15.00, Output: 75.00, CacheRead: 1.50, CacheWrite: 18.75},
		},
		"google": {
			"gemini-1.5-pro":   {Input: 1.25, Output: 5.00},
			"gemini-1.5-flash": {Input: 0.075, Output: 0.30},
		},
	})
}
