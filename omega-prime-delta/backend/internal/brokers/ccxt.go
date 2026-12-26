package brokers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
)

// CCXT adapter factory.
//
// Language choice: the broker layer of this repo is Go (this package), so
// the CCXT-shaped adapter lives here behind the existing Adapter interface
// instead of pulling a JS/Python CCXT runtime into the execution path.
// No CCXT library is vendored and no network call is made: PAPER mode is a
// local simulator, and LIVE mode is a hard-disabled stub.
//
// LIVE LOCKED: NewCCXTAdapter refuses ModeLive unconditionally. There is
// deliberately no environment variable, build tag, or config field that
// enables it; enabling live execution requires a separate reviewed change
// after broker certification, not a runtime switch.

// Mode selects paper simulation or (refused) live execution.
type Mode string

const (
	ModePaper Mode = "paper"
	ModeLive  Mode = "live"
)

// ErrLiveTradingDisabled is returned for every live-mode request.
var ErrLiveTradingDisabled = errors.New(
	"ccxt live mode is hard-disabled: LIVE LOCKED, paper only")

// CCXTConfig configures the CCXT adapter factory.
type CCXTConfig struct {
	Mode     Mode
	Exchange string // e.g. "kraken", "binanceus"; names the paper book only
	Config   Config
}

// CCXTModeFromEnv reads CCXT_MODE, defaulting to paper. A value of "live"
// parses successfully here but is still refused by NewCCXTAdapter; parsing
// never grants execution authority.
func CCXTModeFromEnv() (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(os.Getenv("CCXT_MODE")))) {
	case "", ModePaper:
		return ModePaper, nil
	case ModeLive:
		return ModeLive, nil
	default:
		return "", fmt.Errorf("unknown CCXT_MODE %q: want %q or %q",
			os.Getenv("CCXT_MODE"), ModePaper, ModeLive)
	}
}

// NewCCXTAdapter builds a CCXT-shaped broker adapter.
//
// ModePaper returns a simulated adapter: fills are generated locally, no
// credentials are read, and no network order is ever sent. ModeLive and
// any unknown mode return an error and no adapter (fail-closed).
func NewCCXTAdapter(cfg CCXTConfig, logger *slog.Logger) (Adapter, error) {
	switch cfg.Mode {
	case ModeLive:
		return nil, ErrLiveTradingDisabled
	case ModePaper:
		// fall through
	default:
		return nil, fmt.Errorf("unknown ccxt mode %q: want %q", cfg.Mode, ModePaper)
	}

	exchange := strings.ToLower(strings.TrimSpace(cfg.Exchange))
	if exchange == "" {
		return nil, errors.New("ccxt exchange cannot be empty")
	}
	if logger == nil {
		return nil, errors.New("ccxt logger cannot be nil")
	}

	inner := newSimulatedAdapter("ccxt-paper-"+exchange, cfg.Config, logger)
	if err := inner.ValidateConfig(); err != nil {
		return nil, err
	}
	return &ccxtPaperAdapter{exchange: exchange, inner: inner, logger: logger}, nil
}

type ccxtPaperAdapter struct {
	exchange string
	inner    Adapter
	logger   *slog.Logger
}

func (a *ccxtPaperAdapter) Name() string { return a.inner.Name() }

func (a *ccxtPaperAdapter) ValidateConfig() error { return a.inner.ValidateConfig() }

// SubmitOrder validates the CCXT-shaped order fields, then fills locally.
// It performs no network I/O and reads no credentials.
func (a *ccxtPaperAdapter) SubmitOrder(ctx context.Context, order Order) (Fill, error) {
	if strings.TrimSpace(order.Symbol) == "" {
		return Fill{}, errors.New("ccxt paper: symbol cannot be empty")
	}
	switch strings.ToLower(order.Side) {
	case "buy", "sell":
	default:
		return Fill{}, fmt.Errorf("ccxt paper: side %q must be buy or sell", order.Side)
	}
	switch strings.ToLower(order.Type) {
	case "market", "limit":
	default:
		return Fill{}, fmt.Errorf("ccxt paper: type %q must be market or limit", order.Type)
	}
	if order.Price <= 0 {
		return Fill{}, errors.New("ccxt paper: reference price must be > 0")
	}
	a.logger.Info("ccxt paper order accepted (simulated, no network)",
		"exchange", a.exchange, "order_id", order.ID, "symbol", order.Symbol)
	return a.inner.SubmitOrder(ctx, order)
}

func (a *ccxtPaperAdapter) Close(ctx context.Context) error {
	return a.inner.Close(ctx)
}
