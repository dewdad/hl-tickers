// Command hltick — HyperLiquid market-data CLI for agentic tooling.
//
// Output is JSON-only and unconditional. Every response carries a
// schema-versioned envelope (schema_version, source, observed_at_ms) so
// downstream consumers can reject incompatible versions cleanly.
//
// Subcommands:
//   universe                     list every HL listing (native + builder dexes)
//   quote SYM [SYM...]           snapshot mid/mark/oracle/change% per symbol
//   snapshot SYM                 full per-symbol snapshot (OI, funding, vol)
//   candles SYM --interval --hours   OHLCV history
//   stream --duration --symbols  WS allMids stream (best-effort)
//   wallet 0x...                 public wallet positions + PnL
//
// Behaviour notes:
//   - parseF returns (float64, error). Parse failures become a *_error JSON
//     field rather than a silent zero.
//   - All commands write a JSON error envelope to stdout on failure and
//     exit non-zero.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/brayden967/hl-tickers/TUI/hl"
	"github.com/spf13/cobra"
)

// ----- shared envelope + helpers -----

const schemaVersion = "1"

func newClient() *hl.Client { return hl.NewClient() }

func emit(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func errEnvelope(err error) any {
	return map[string]any{
		"ok":             false,
		"schema_version": schemaVersion,
		"observed_at_ms": nowMs(),
		"error":          err.Error(),
	}
}

func bail(err error) {
	if err != nil {
		emit(errEnvelope(err))
		os.Exit(1)
	}
}

// parseF — explicit error handling. Empty string is meaningfully zero (HL
// asset_ctx fields are sometimes "" before the first publish). Any other
// non-numeric input returns the parse error so the caller can surface it.
func parseF(s string) (float64, error) {
	if s == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", s, err)
	}
	return f, nil
}

// fetchPrice runs parseF and returns the value plus an optional pointer-to-error
// for direct embedding in JSON rows (preserves "null" semantics on success).
func fetchPrice(s string) (float64, *string) {
	f, err := parseF(s)
	if err != nil {
		msg := err.Error()
		return 0, &msg
	}
	return f, nil
}

func nowMs() int64 { return time.Now().UnixMilli() }

// instrumentType maps Kind to the normalized instrument-type string used by
// downstream consumers (Python wrapper, MarketRouter corroboration registry).
func instrumentType(kind string) string {
	switch kind {
	case "crypto":
		return "perp_crypto"
	case "equity":
		return "perp_equity"
	case "commodity":
		return "perp_commodity"
	case "forex":
		return "perp_forex"
	case "index":
		return "perp_index"
	default:
		return "perp"
	}
}

// ----- root + main -----

var rootCmd = &cobra.Command{
	Use:   "hltick",
	Short: "HyperLiquid market-data CLI (JSON output, no auth)",
}

func main() {
	rootCmd.AddCommand(quoteCmd, snapshotCmd, candlesCmd, streamCmd, walletCmd, universeCmd)
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

// ----- universe -----

type universeOut struct {
	SchemaVersion string            `json:"schema_version"`
	Source        string            `json:"source"`
	ObservedAtMs  int64             `json:"observed_at_ms"`
	OK            bool              `json:"ok"`
	Total         int               `json:"total"`
	ByKind        map[string]int    `json:"by_kind"`
	Listings      []universeListing `json:"listings"`
}

type universeListing struct {
	Coin           string `json:"coin"`
	Display        string `json:"display"`
	Dex            string `json:"dex"`
	Kind           string `json:"asset_kind"`
	SzDecimals     int    `json:"sz_decimals"`
	InstrumentType string `json:"instrument_type"`
}

var universeCmd = &cobra.Command{
	Use:   "universe",
	Short: "List every HyperLiquid listing (native crypto + builder dexes)",
	Run: func(_ *cobra.Command, _ []string) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		u, _, err := hl.BuildUniverse(ctx, newClient())
		bail(err)
		out := universeOut{
			SchemaVersion: schemaVersion,
			Source:        "hl_info",
			ObservedAtMs:  nowMs(),
			OK:            true,
			Total:         len(u.Listings),
			ByKind:        map[string]int{},
			Listings:      make([]universeListing, 0, len(u.Listings)),
		}
		for _, l := range u.Listings {
			out.ByKind[l.Kind.String()]++
			out.Listings = append(out.Listings, universeListing{
				Coin:           l.Coin,
				Display:        l.Display,
				Dex:            l.Dex,
				Kind:           l.Kind.String(),
				SzDecimals:     l.SzDecimals,
				InstrumentType: instrumentType(l.Kind.String()),
			})
		}
		emit(out)
	},
}

// ----- quote -----

type quoteRow struct {
	Input          string  `json:"input"`
	Coin           string  `json:"coin,omitempty"`
	Resolved       bool    `json:"resolved"`
	MidPx          float64 `json:"mid_px"`
	MidPxError     *string `json:"mid_px_error,omitempty"`
	MarkPx         float64 `json:"mark_px"`
	MarkPxError    *string `json:"mark_px_error,omitempty"`
	OraclePx       float64 `json:"oracle_px"`
	OraclePxError  *string `json:"oracle_px_error,omitempty"`
	PrevDayPx      float64 `json:"prev_day_px"`
	ChangePct      float64 `json:"change_pct"`
	Kind           string  `json:"asset_kind,omitempty"`
	InstrumentType string  `json:"instrument_type,omitempty"`
	Source         string  `json:"source"`
	ObservedAtMs   int64   `json:"observed_at_ms"`
	VenueTsMs      *int64  `json:"venue_ts_ms"`
}

type quoteOut struct {
	SchemaVersion string     `json:"schema_version"`
	Source        string     `json:"source"`
	ObservedAtMs  int64      `json:"observed_at_ms"`
	OK            bool       `json:"ok"`
	Rows          []quoteRow `json:"rows"`
}

var quoteCmd = &cobra.Command{
	Use:   "quote SYM [SYM...]",
	Short: "Snapshot mid/mark/oracle/change% for one or more symbols",
	Args:  cobra.MinimumNArgs(1),
	Run: func(_ *cobra.Command, args []string) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		c := newClient()
		u, _, err := hl.BuildUniverse(ctx, c)
		bail(err)
		// Refresh the native-crypto AssetCtx to maximize freshness on hot
		// coins. Builder-dex coins keep the BuildUniverse-time snapshot;
		// fetching them all here would be ~12 round-trips per quote call.
		meta, ctxs, err := c.MetaAndAssetCtxs(ctx, "")
		var nativeIdx map[string]hl.AssetCtx
		if err == nil {
			nativeIdx = make(map[string]hl.AssetCtx, len(meta.Universe))
			for i, a := range meta.Universe {
				if i < len(ctxs) {
					nativeIdx[a.Name] = ctxs[i]
				}
			}
		}
		now := nowMs()
		rows := make([]quoteRow, 0, len(args))
		for _, in := range args {
			row := quoteRow{Input: in, Source: "hl_info", ObservedAtMs: now}
			l, ok := u.Resolve(in)
			if !ok {
				rows = append(rows, row)
				continue
			}
			row.Resolved = true
			row.Coin = l.Coin
			row.Kind = l.Kind.String()
			row.InstrumentType = instrumentType(l.Kind.String())
			ctxBlob := l.Snapshot
			if c2, found := nativeIdx[l.Coin]; found {
				ctxBlob = c2
			}
			row.MidPx, row.MidPxError = fetchPrice(ctxBlob.MidPx)
			row.MarkPx, row.MarkPxError = fetchPrice(ctxBlob.MarkPx)
			row.OraclePx, row.OraclePxError = fetchPrice(ctxBlob.OraclePx)
			row.PrevDayPx, _ = fetchPrice(ctxBlob.PrevDayPx)
			if row.PrevDayPx > 0 {
				row.ChangePct = (row.MarkPx - row.PrevDayPx) / row.PrevDayPx * 100
			}
			rows = append(rows, row)
		}
		emit(quoteOut{
			SchemaVersion: schemaVersion,
			Source:        "hl_info",
			ObservedAtMs:  now,
			OK:            true,
			Rows:          rows,
		})
	},
}

// ----- snapshot -----

type snapshotRow struct {
	Coin           string  `json:"coin"`
	MarkPx         float64 `json:"mark_px"`
	OraclePx       float64 `json:"oracle_px"`
	MidPx          float64 `json:"mid_px"`
	PrevDayPx      float64 `json:"prev_day_px"`
	OpenInterest   float64 `json:"open_interest"`
	Funding        float64 `json:"funding"`
	DayNtlVolume   float64 `json:"day_ntl_volume"`
	Premium        float64 `json:"premium"`
	Kind           string  `json:"asset_kind"`
	InstrumentType string  `json:"instrument_type"`
	Dex            string  `json:"dex"`
}

type snapshotOut struct {
	SchemaVersion string      `json:"schema_version"`
	Source        string      `json:"source"`
	ObservedAtMs  int64       `json:"observed_at_ms"`
	OK            bool        `json:"ok"`
	Snapshot      snapshotRow `json:"snapshot"`
}

var snapshotCmd = &cobra.Command{
	Use:   "snapshot SYM",
	Short: "Full snapshot: mark, oracle, OI, funding, 24h volume",
	Args:  cobra.ExactArgs(1),
	Run: func(_ *cobra.Command, args []string) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		c := newClient()
		u, _, err := hl.BuildUniverse(ctx, c)
		bail(err)
		l, ok := u.Resolve(args[0])
		if !ok {
			emit(errEnvelope(fmt.Errorf("symbol %q not found in HL universe", args[0])))
			os.Exit(1)
		}
		s := l.Snapshot
		mark, _ := parseF(s.MarkPx)
		oracle, _ := parseF(s.OraclePx)
		mid, _ := parseF(s.MidPx)
		prevDay, _ := parseF(s.PrevDayPx)
		oi, _ := parseF(s.OpenInterest)
		funding, _ := parseF(s.Funding)
		dayVol, _ := parseF(s.DayNtlVlm)
		premium, _ := parseF(s.Premium)
		emit(snapshotOut{
			SchemaVersion: schemaVersion,
			Source:        "hl_info",
			ObservedAtMs:  nowMs(),
			OK:            true,
			Snapshot: snapshotRow{
				Coin:           l.Coin,
				MarkPx:         mark,
				OraclePx:       oracle,
				MidPx:          mid,
				PrevDayPx:      prevDay,
				OpenInterest:   oi,
				Funding:        funding,
				DayNtlVolume:   dayVol,
				Premium:        premium,
				Kind:           l.Kind.String(),
				InstrumentType: instrumentType(l.Kind.String()),
				Dex:            l.Dex,
			},
		})
	},
}

// ----- candles -----

type candleRow struct {
	OpenTime  int64   `json:"t"`
	CloseTime int64   `json:"T"`
	Coin      string  `json:"s"`
	Interval  string  `json:"i"`
	Open      float64 `json:"o"`
	High      float64 `json:"h"`
	Low       float64 `json:"l"`
	Close     float64 `json:"c"`
	Volume    float64 `json:"v"`
	Trades    int     `json:"n"`
}

type candlesOut struct {
	SchemaVersion string      `json:"schema_version"`
	Source        string      `json:"source"`
	ObservedAtMs  int64       `json:"observed_at_ms"`
	OK            bool        `json:"ok"`
	Coin          string      `json:"coin"`
	Interval      string      `json:"interval"`
	Count         int         `json:"count"`
	Candles       []candleRow `json:"candles"`
}

var (
	candlesInterval string
	candlesHours    int
)

func init() {
	candlesCmd.Flags().StringVar(&candlesInterval, "interval", "1h", "candle interval (1m,5m,15m,1h,4h,1d)")
	candlesCmd.Flags().IntVar(&candlesHours, "hours", 24, "lookback window in hours")
	streamCmd.Flags().StringVar(&streamDuration, "duration", "30s", "how long to stream (Go duration string)")
	streamCmd.Flags().StringVar(&streamSymbols, "symbols", "", "comma-separated symbol filter (default: all mids)")
}

var candlesCmd = &cobra.Command{
	Use:   "candles SYM",
	Short: "OHLCV candles for SYM over the last --hours at --interval",
	Args:  cobra.ExactArgs(1),
	Run: func(_ *cobra.Command, args []string) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		c := newClient()
		u, _, err := hl.BuildUniverse(ctx, c)
		bail(err)
		l, ok := u.Resolve(args[0])
		if !ok {
			emit(errEnvelope(fmt.Errorf("symbol %q not found in HL universe", args[0])))
			os.Exit(1)
		}
		if candlesHours <= 0 {
			emit(errEnvelope(fmt.Errorf("--hours must be > 0 (got %d)", candlesHours)))
			os.Exit(1)
		}
		end := time.Now().UnixMilli()
		start := end - int64(candlesHours)*60*60*1000
		raw, err := c.CandleSnapshot(ctx, l.Coin, candlesInterval, start, end)
		bail(err)
		out := candlesOut{
			SchemaVersion: schemaVersion,
			Source:        "hl_info",
			ObservedAtMs:  nowMs(),
			OK:            true,
			Coin:          l.Coin,
			Interval:      candlesInterval,
			Count:         len(raw),
			Candles:       make([]candleRow, 0, len(raw)),
		}
		for _, k := range raw {
			o, _ := parseF(k.O)
			h, _ := parseF(k.H)
			lo, _ := parseF(k.L)
			cl, _ := parseF(k.C)
			v, _ := parseF(k.V)
			out.Candles = append(out.Candles, candleRow{
				OpenTime:  k.T,
				CloseTime: k.TC,
				Coin:      k.S,
				Interval:  k.I,
				Open:      o,
				High:      h,
				Low:       lo,
				Close:     cl,
				Volume:    v,
				Trades:    k.N,
			})
		}
		emit(out)
	},
}

// ----- stream -----

var (
	streamDuration string
	streamSymbols  string
)

type streamLine struct {
	SchemaVersion string             `json:"schema_version"`
	Source        string             `json:"source"`
	ObservedAtMs  int64              `json:"observed_at_ms"`
	Mids          map[string]float64 `json:"mids"`
}

var streamCmd = &cobra.Command{
	Use:   "stream",
	Short: "Subscribe to allMids over WebSocket and emit JSON snapshots (best-effort)",
	Run: func(_ *cobra.Command, _ []string) {
		dur, err := time.ParseDuration(streamDuration)
		if err != nil {
			emit(errEnvelope(fmt.Errorf("--duration parse: %w", err)))
			os.Exit(1)
		}
		var filter map[string]bool
		if streamSymbols != "" {
			filter = map[string]bool{}
			for _, s := range strings.Split(streamSymbols, ",") {
				s = strings.TrimSpace(s)
				if s != "" {
					filter[s] = true
				}
			}
		}

		ws := hl.NewWS()
		ctx, cancel := context.WithTimeout(context.Background(), dur)
		defer cancel()
		go ws.Run(ctx)

		// Streaming output: write one JSON object per line, no pretty-printing.
		// This matches the JSONL convention so consumers can `read line; jq -c .`
		// without buffering.
		enc := json.NewEncoder(os.Stdout)
		for {
			select {
			case <-ctx.Done():
				return
			case mids, ok := <-ws.Mids:
				if !ok {
					return
				}
				out := streamLine{
					SchemaVersion: schemaVersion,
					Source:        "hl_ws",
					ObservedAtMs:  nowMs(),
				}
				if filter != nil {
					out.Mids = make(map[string]float64, len(filter))
					for k, v := range mids {
						if filter[k] {
							out.Mids[k] = v
						}
					}
				} else {
					out.Mids = mids
				}
				_ = enc.Encode(out)
			}
		}
	},
}

// ----- wallet -----

var addrRe = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

type positionRow struct {
	Coin           string `json:"coin"`
	Size           string `json:"size"`
	EntryPx        string `json:"entry_px"`
	PositionValue  string `json:"position_value"`
	UnrealizedPnl  string `json:"unrealized_pnl"`
	ReturnOnEquity string `json:"return_on_equity"`
	LiquidationPx  string `json:"liquidation_px"`
	LeverageType   string `json:"leverage_type"`
	LeverageValue  int    `json:"leverage_value"`
}

type walletOut struct {
	SchemaVersion string        `json:"schema_version"`
	Source        string        `json:"source"`
	ObservedAtMs  int64         `json:"observed_at_ms"`
	OK            bool          `json:"ok"`
	Address       string        `json:"address"`
	AccountValue  string        `json:"account_value"`
	Withdrawable  string        `json:"withdrawable"`
	Positions     []positionRow `json:"positions"`
}

var walletCmd = &cobra.Command{
	Use:   "wallet 0x...",
	Short: "Public wallet positions + PnL via clearinghouseState",
	Args:  cobra.ExactArgs(1),
	Run: func(_ *cobra.Command, args []string) {
		addr := strings.TrimSpace(args[0])
		if !addrRe.MatchString(addr) {
			emit(errEnvelope(fmt.Errorf("invalid 0x address: %q (want 0x + 40 hex chars)", addr)))
			os.Exit(1)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		state, err := newClient().ClearinghouseState(ctx, addr)
		bail(err)
		out := walletOut{
			SchemaVersion: schemaVersion,
			Source:        "hl_info",
			ObservedAtMs:  nowMs(),
			OK:            true,
			Address:       addr,
			AccountValue:  state.MarginSummary.AccountValue,
			Withdrawable:  state.Withdrawable,
			Positions:     make([]positionRow, 0, len(state.AssetPositions)),
		}
		for _, p := range state.AssetPositions {
			rp := p.Position
			out.Positions = append(out.Positions, positionRow{
				Coin:           rp.Coin,
				Size:           rp.Szi,
				EntryPx:        rp.EntryPx,
				PositionValue:  rp.PositionValue,
				UnrealizedPnl:  rp.UnrealizedPnl,
				ReturnOnEquity: rp.ReturnOnEquity,
				LiquidationPx:  rp.LiquidationPx,
				LeverageType:   rp.Leverage.Type,
				LeverageValue:  rp.Leverage.Value,
			})
		}
		emit(out)
	},
}
