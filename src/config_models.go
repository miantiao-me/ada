package ada

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/wire"
)

type ModelSpec struct {
	Name      string   `json:"name"`
	API       string   `json:"api"`
	BaseURL   string   `json:"base_url"`
	Reasoning bool     `json:"reasoning"`
	NoTools   bool     `json:"no_tools,omitempty"`
	Efforts   []string `json:"efforts,omitempty"`
	Images    bool     `json:"images,omitempty"`
	PDF       bool     `json:"pdf,omitempty"`
	Audio     bool     `json:"audio,omitempty"`
	Context   int      `json:"context"`
	MaxOutput int      `json:"max_output"`
	Cost      struct {
		Input      float64 `json:"input"`
		Output     float64 `json:"output"`
		CacheRead  float64 `json:"cache_read"`
		CacheWrite float64 `json:"cache_write"`
	} `json:"cost"`
	Fast struct {
		Tier   string  `json:"tier"`
		Factor float64 `json:"factor"`
	} `json:"fast"`
	inferPDF   bool
	inferAudio bool
}

func (m *ModelSpec) UnmarshalJSON(data []byte) error {
	return m.readJSON(data, "")
}

func (m *ModelSpec) readJSON(data []byte, defaultName string) error {
	bound := int64(min(math.MaxUint32, math.MaxInt))
	*m = ModelSpec{
		Name:    defaultName,
		Context: defaultModelContext, MaxOutput: defaultModelMaxOutput,
		inferPDF: true, inferAudio: true,
	}
	// Catalog files can repeat fields. Apply each value as it is read so a later
	// cost object, for example, only updates the rates that it supplies.
	err := wire.ReadObjectFields(data, func(field string, value json.RawMessage) error {
		switch field {
		case "name":
			if configKind(value) == '"' {
				m.Name = configString(value)
			}
		case "api":
			if name := configString(value); name != "" {
				m.API = registryAPI(name)
			}
		case "base_url":
			m.BaseURL = cmp.Or(configString(value), m.BaseURL)
		case "context":
			m.Context = int(min(max(configInt(value, defaultModelContext), 0), bound))
		case "max_output":
			m.MaxOutput = int(min(max(configInt(value, defaultModelMaxOutput), 0), bound))
		case "no_tools":
			m.NoTools = string(value) == "true"
		case "reasoning":
			m.Reasoning = string(value) == "true"
		case "efforts":
			if configKind(value) == '[' {
				m.Efforts = configStrings(configArray(value))
			}
		case "images":
			m.Images = string(value) == "true"
		case "pdf":
			m.PDF, m.inferPDF = string(value) == "true", false
		case "audio":
			m.Audio, m.inferAudio = string(value) == "true", false
		case "cost":
			return m.readCost(value)
		case "fast":
			return m.readFast(value)
		}
		return nil
	})
	m.Reasoning = m.Reasoning || len(m.Efforts) > 0
	return err
}

func (m *ModelSpec) readCost(data []byte) error {
	return wire.ReadObjectFields(data, func(field string, value json.RawMessage) error {
		switch field {
		case "input":
			m.Cost.Input = configFloat(value)
		case "output":
			m.Cost.Output = configFloat(value)
		case "cache_read":
			m.Cost.CacheRead = configFloat(value)
		case "cache_write":
			m.Cost.CacheWrite = configFloat(value)
		}
		return nil
	})
}

func (m *ModelSpec) readFast(data []byte) error {
	return wire.ReadObjectFields(data, func(field string, value json.RawMessage) error {
		switch field {
		case "tier":
			if configKind(value) == '"' {
				m.Fast.Tier = ""
				if tier := configString(value); tier == "fast" || tier == "priority" {
					m.Fast.Tier = tier
				}
			}
		case "factor":
			if factor := configFloat(value); factor > 0 {
				m.Fast.Factor = factor
			}
		}
		return nil
	})
}

type Provider struct {
	Name         string               `json:"name"`
	API          string               `json:"api"`
	BaseURL      string               `json:"base_url"`
	APIKey       any                  `json:"api_key"`
	Env          any                  `json:"env"`
	CacheControl bool                 `json:"cache_control,omitempty"`
	Headers      map[string]string    `json:"headers"`
	Models       map[string]ModelSpec `json:"models"`

	modelOrder       []string
	repositoryConfig bool
}

func (p *Provider) UnmarshalJSON(data []byte) error {
	fields := configObject(data)
	if fields == nil && !bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("expected a JSON object")
	}
	*p = Provider{
		Name:         configString(fields["name"]),
		API:          configString(fields["api"]),
		BaseURL:      configString(fields["base_url"]),
		CacheControl: string(fields["cache_control"]) == "true",
	}
	if items := configArray(fields["env"]); len(items) > 0 {
		p.Env = configStrings(items)
	}
	switch key := fields["api_key"]; configKind(key) {
	case 'f':
		p.APIKey = false
	case '"':
		p.APIKey = configString(key)
	case '{':
		ref := configObject(key)
		p.APIKey = map[string]any{
			"env":      configString(ref["env"]),
			"keychain": configString(ref["keychain"]),
		}
	}
	if headers := configObject(fields["headers"]); len(headers) > 0 {
		p.Headers = make(map[string]string, len(headers))
		for name, raw := range headers {
			if configKind(raw) == '"' {
				p.Headers[name] = configString(raw)
			}
		}
	}
	if raw := fields["models"]; configKind(raw) == '{' {
		list, err := decodeProviderModels(raw)
		if err != nil {
			return err
		}
		p.Models, p.modelOrder = list.values, list.order
	}
	return nil
}

// Model alternatives follow catalog order. Maps still provide direct model lookup.
func decodeProviderModels(data []byte) (orderedObject[ModelSpec], error) {
	var entries orderedObject[json.RawMessage]
	if err := json.Unmarshal(data, &entries); err != nil {
		return orderedObject[ModelSpec]{}, err
	}
	models := make(map[string]ModelSpec, len(entries.values))
	for _, id := range entries.order {
		var spec ModelSpec
		if err := spec.readJSON(entries.values[id], id); err != nil {
			return orderedObject[ModelSpec]{}, err
		}
		models[id] = spec
	}
	return orderedObject[ModelSpec]{values: models, order: entries.order}, nil
}

func (p Provider) orderedModelIDs() []string {
	return orderedKeys(p.Models, p.modelOrder)
}

func (p Provider) modelSpec(provider, id string) ModelSpec {
	m, listed := p.Models[id]
	if !listed && p.BaseURL != "" {
		m = ModelSpec{Name: id, Context: defaultModelContext, MaxOutput: defaultModelMaxOutput}
	}
	m.API = canonicalWireAPI(cmp.Or(m.API, p.API))
	m.BaseURL = strings.TrimRight(cmp.Or(m.BaseURL, p.BaseURL), "/")
	m.Reasoning = m.Reasoning || len(m.Efforts) > 0
	return m.withInferredMedia(provider, p.API)
}

func (m ModelSpec) withInferredMedia(provider, api string) ModelSpec {
	if m.Images && (m.inferPDF || m.inferAudio) {
		p := plugins.Lookup(cmp.Or(m.API, api))
		if m.inferPDF {
			m.PDF = p != nil && (p.PDF || slices.Contains(p.PDFProviders, provider))
		}
		if m.inferAudio {
			m.Audio = p != nil && p.InferAudio
		}
	}
	m.inferPDF, m.inferAudio = false, false
	return m
}

func (c *Config) decodeProviders(data []byte, trusted bool) error {
	if c.ignoreProviders {
		return nil
	}
	if configKind(data) != '{' {
		// The first providers value determines whether later objects can extend it.
		c.ignoreProviders = c.Providers == nil
		return nil
	}
	var entries orderedObject[json.RawMessage]
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	if c.Providers == nil {
		c.Providers = make(map[string]Provider, len(entries.order))
	}
	order := slices.Clone(c.providerOrder)
	for _, name := range entries.order {
		var provider Provider
		if raw := entries.values[name]; configKind(raw) == '{' {
			if err := json.Unmarshal(raw, &provider); err != nil {
				return err
			}
		}
		provider.repositoryConfig = !trusted
		if _, exists := c.Providers[name]; !exists {
			order = append(order, name)
		}
		c.Providers[name] = provider
	}
	c.providerOrder = order
	return nil
}
