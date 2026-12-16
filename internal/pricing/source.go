package pricing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"time"
)

// DefaultModelsDevURL is the canonical models.dev catalog endpoint.
const DefaultModelsDevURL = "https://models.dev/api.json"

// Source is anything that can produce a price Table.
// Implementations should be safe to call concurrently from a single refresher
// loop (one call at a time is fine).
type Source interface {
	Fetch(ctx context.Context) (*Table, error)
}

// ModelsDevSource fetches https://models.dev/api.json and keeps the
// first-party vendors' price lists. The upstream schema is:
//
//	{
//	  "<provider_id>": {
//	    "models": {
//	      "<model_id>": { "cost": { "input": ..., "output": ..., "cache_read": ..., "cache_write": ..., "tiers": [...] } }
//	    }
//	  }
//	}
//
// See ParseModelsDev for which providers survive.
type ModelsDevSource struct {
	URL    string
	Client *http.Client
}

// NewModelsDevSource returns a source pointing at the public endpoint with a
// 30s HTTP timeout. Pass a custom URL for staging/mirrors.
func NewModelsDevSource(url string) *ModelsDevSource {
	if url == "" {
		url = DefaultModelsDevURL
	}
	return &ModelsDevSource{
		URL:    url,
		Client: &http.Client{Timeout: 30 * time.Second},
	}
}

type modelsDevModel struct {
	// Cost decodes directly into PricePerMTok; its `tiers` JSON tag picks up
	// the long-context override array. We intentionally do NOT decode the
	// sibling "context_over_200k" key — it duplicates the first tier entry
	// and the array form is canonical.
	Cost *PricePerMTok `json:"cost"`
}

type modelsDevProvider struct {
	Models map[string]modelsDevModel `json:"models"`
}

func (s *ModelsDevSource) Fetch(ctx context.Context) (*Table, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", s.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("fetch %s: status %d", s.URL, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20)) // 16 MiB hard cap
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.URL, err)
	}
	return ParseModelsDev(raw)
}

// ParseModelsDev turns a models.dev document into a Table. Only the vendors
// on the firstParty allow-list are kept, each under its own id — a model sold
// by several of them keeps one price per vendor instead of the last one read
// winning. The Redis warm copy is written in the same shape (marshalCache)
// and read back through here.
func ParseModelsDev(raw []byte) (*Table, error) {
	var providers map[string]modelsDevProvider
	if err := json.Unmarshal(raw, &providers); err != nil {
		return nil, fmt.Errorf("decode models.dev: %w", err)
	}
	prices := make(map[string]map[string]PricePerMTok, len(firstParty))
	for _, id := range slices.Sorted(maps.Keys(providers)) {
		if _, ok := firstParty[id]; !ok {
			continue
		}
		p := providers[id]
		list := make(map[string]PricePerMTok, len(p.Models))
		for mid, m := range p.Models {
			// Skip entries with no real pricing (free / unspecified). Lets the
			// lookup report "unknown" instead of returning 0 for a known model.
			if m.Cost == nil || (m.Cost.Input == 0 && m.Cost.Output == 0) {
				continue
			}
			list[mid] = *m.Cost
		}
		if len(list) > 0 {
			prices[id] = list
		}
	}
	return buildTable(prices), nil
}

// marshalCache encodes a Table back into the models.dev provider shape, so the
// Redis warm copy goes through the same ParseModelsDev as the upstream body.
// Only the kept vendors and their prices are written.
func marshalCache(t *Table) ([]byte, error) {
	out := make(map[string]modelsDevProvider, len(t.Providers))
	for id, models := range t.Providers {
		p := modelsDevProvider{Models: make(map[string]modelsDevModel, len(models))}
		for mid, price := range models {
			p.Models[mid] = modelsDevModel{Cost: &price}
		}
		out[id] = p
	}
	return json.Marshal(out)
}
