package main

import (
	"context"
	"log/slog"
	"maps"
	"time"

	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/agent"
	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/pricing"
	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/protocol"
	storesqlite "github.com/coco-papiyon/maatgen/apps/agent-manager/internal/storage/sqlite"
	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/toolconfig"
)

func checkProviderAvailability(ctx context.Context, adapters []agent.Adapter) map[protocol.AgentName]bool {
	available := agent.AvailableProviders(ctx, adapters)
	// Copilot's adapter checks the CLI when a Run starts.
	available[protocol.AgentCopilot] = true
	for name, ok := range available {
		if !ok && ctx.Err() != context.Canceled {
			slog.Info("agent CLI is unavailable; hiding it from the provider list", "provider", name)
		}
	}
	return available
}

func discoverCodexModels(ctx context.Context, config toolconfig.Config) toolconfig.Config {
	if config.ManualCodexModels {
		return config
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	models, err := toolconfig.DiscoverCodexModels(ctx, "codex")
	if err != nil {
		slog.Debug("using configured Codex models", "error", err)
		return config
	}
	return toolconfig.ApplyCodexModels(config, models)
}

func refreshModelPricing(ctx context.Context, store *storesqlite.Store, providers []protocol.Provider) {
	pricingModels := make(map[string][]string)
	fallbackModels := make(map[string]string)
	for _, provider := range providers {
		pricingModels[string(provider.ID)] = provider.Models
		fallback := provider.DefaultModel
		if fallback == "" && len(provider.Models) > 0 {
			fallback = provider.Models[0]
		}
		if fallback != "auto" {
			fallbackModels[string(provider.ID)] = fallback
		}
	}
	fetchCtx, cancelFetch := context.WithTimeout(ctx, 10*time.Second)
	rates := (pricing.Fetcher{}).Refresh(fetchCtx, pricingModels)
	cancelFetch()

	pricingCtx, cancelPricing := context.WithTimeout(ctx, 10*time.Second)
	defer cancelPricing()
	for _, value := range rates {
		_ = store.UpsertModelPricing(pricingCtx, value)
	}
	for _, value := range pricing.Static() {
		_ = store.UpsertModelPricing(pricingCtx, value)
	}
	for i := range providers {
		providers[i] = providerWithStoredPricing(pricingCtx, store, providers[i])
	}
	if backfilled, err := store.BackfillRunCosts(pricingCtx, fallbackModels); err != nil {
		if ctx.Err() == nil {
			slog.Warn("historical run cost backfill failed", "error", err)
		}
	} else if backfilled > 0 {
		slog.Info("backfilled historical run costs", "count", backfilled)
	}
}

func providerWithStoredPricing(ctx context.Context, store *storesqlite.Store, provider protocol.Provider) protocol.Provider {
	provider.Pricing = maps.Clone(provider.Pricing)
	for _, model := range provider.Models {
		price, err := store.GetModelPricing(ctx, string(provider.ID), model)
		if err != nil {
			continue
		}
		if provider.Pricing == nil {
			provider.Pricing = make(map[string]*protocol.ModelPricingInfo)
		}
		provider.Pricing[model] = &protocol.ModelPricingInfo{
			InputPerMillion:  price.InputPerMillion,
			OutputPerMillion: price.OutputPerMillion,
		}
	}
	return provider
}
