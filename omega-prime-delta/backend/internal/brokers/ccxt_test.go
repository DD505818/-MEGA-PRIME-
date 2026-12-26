package brokers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testConfig() Config {
	return Config{RequestTimeout: time.Second, DefaultLatency: time.Millisecond}
}

// Live mode must refuse unconditionally: every exchange, and even with
// plausible-looking credential/mode environment variables present.
func TestCCXTLiveModeAlwaysRefused(t *testing.T) {
	t.Setenv("CCXT_MODE", "live")
	t.Setenv("CCXT_API_KEY", "not-a-real-key")
	t.Setenv("CCXT_API_SECRET", "not-a-real-secret")
	t.Setenv("LIVE_TRADING_ENABLED", "true")

	for _, exchange := range []string{"kraken", "binanceus", "coinbase", ""} {
		adapter, err := NewCCXTAdapter(CCXTConfig{
			Mode: ModeLive, Exchange: exchange, Config: testConfig(),
		}, testLogger())
		if !errors.Is(err, ErrLiveTradingDisabled) {
			t.Fatalf("exchange %q: err = %v, want ErrLiveTradingDisabled", exchange, err)
		}
		if adapter != nil {
			t.Fatalf("exchange %q: adapter = %v, want nil", exchange, adapter)
		}
	}
}

func TestCCXTUnknownModeRefused(t *testing.T) {
	for _, mode := range []Mode{"", "sandbox", "LIVE", "prod"} {
		adapter, err := NewCCXTAdapter(CCXTConfig{
			Mode: mode, Exchange: "kraken", Config: testConfig(),
		}, testLogger())
		if err == nil || adapter != nil {
			t.Fatalf("mode %q: adapter = %v, err = %v; want nil adapter and error",
				mode, adapter, err)
		}
	}
}

func TestCCXTPaperFill(t *testing.T) {
	adapter, err := NewCCXTAdapter(CCXTConfig{
		Mode: ModePaper, Exchange: "Kraken", Config: testConfig(),
	}, testLogger())
	if err != nil {
		t.Fatalf("NewCCXTAdapter(paper): %v", err)
	}
	if adapter.Name() != "ccxt-paper-kraken" {
		t.Fatalf("Name() = %q, want ccxt-paper-kraken", adapter.Name())
	}

	fill, err := adapter.SubmitOrder(context.Background(), Order{
		ID: "paper-1", Symbol: "BTC/USD", Side: "buy", Type: "limit",
		Quantity: 0.01, Price: 50000,
	})
	if err != nil {
		t.Fatalf("SubmitOrder(paper): %v", err)
	}
	if fill.Status != "filled" || fill.FilledQty != 0.01 || fill.AveragePrice != 50000 {
		t.Fatalf("fill = %+v, want filled 0.01 @ 50000", fill)
	}
	if fill.Broker != "ccxt-paper-kraken" {
		t.Fatalf("fill.Broker = %q, want ccxt-paper-kraken", fill.Broker)
	}
	if err := adapter.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestCCXTPaperRejectsMalformedOrders(t *testing.T) {
	adapter, err := NewCCXTAdapter(CCXTConfig{
		Mode: ModePaper, Exchange: "kraken", Config: testConfig(),
	}, testLogger())
	if err != nil {
		t.Fatalf("NewCCXTAdapter(paper): %v", err)
	}
	base := Order{
		ID: "paper-2", Symbol: "BTC/USD", Side: "sell", Type: "market",
		Quantity: 0.01, Price: 50000,
	}
	cases := map[string]func(*Order){
		"empty symbol": func(o *Order) { o.Symbol = "" },
		"bad side":     func(o *Order) { o.Side = "hold" },
		"bad type":     func(o *Order) { o.Type = "stop" },
		"zero price":   func(o *Order) { o.Price = 0 },
		"zero qty":     func(o *Order) { o.Quantity = 0 },
		"empty id":     func(o *Order) { o.ID = "" },
	}
	for name, mutate := range cases {
		order := base
		mutate(&order)
		if _, err := adapter.SubmitOrder(context.Background(), order); err == nil {
			t.Fatalf("%s: SubmitOrder succeeded, want error", name)
		}
	}
}

func TestCCXTModeFromEnv(t *testing.T) {
	t.Setenv("CCXT_MODE", "")
	if mode, err := CCXTModeFromEnv(); err != nil || mode != ModePaper {
		t.Fatalf("unset: mode = %q, err = %v; want paper, nil", mode, err)
	}
	t.Setenv("CCXT_MODE", "live")
	mode, err := CCXTModeFromEnv()
	if err != nil || mode != ModeLive {
		t.Fatalf("live: mode = %q, err = %v; want live, nil", mode, err)
	}
	// Parsing "live" grants nothing: the factory still refuses it.
	if _, err := NewCCXTAdapter(CCXTConfig{
		Mode: mode, Exchange: "kraken", Config: testConfig(),
	}, testLogger()); !errors.Is(err, ErrLiveTradingDisabled) {
		t.Fatalf("factory with env live: err = %v, want ErrLiveTradingDisabled", err)
	}
	t.Setenv("CCXT_MODE", "bogus")
	if _, err := CCXTModeFromEnv(); err == nil {
		t.Fatal("bogus CCXT_MODE: want error, got nil")
	}
}
