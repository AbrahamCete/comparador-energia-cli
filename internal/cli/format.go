package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/AbrahamCete/comparador-energia-cli/internal/cnmc"
)

// sanitizeText removes ANSI escape sequences (CSI/OSC/ESC), ASCII/C1 control chars,
// Unicode BiDi overrides/isolates/marks, and Unicode line/paragraph separators.
func sanitizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b {
			if i+1 < len(runes) {
				next := runes[i+1]
				if next == '[' {
					i += 2
					for i < len(runes) && (runes[i] < 0x40 || runes[i] > 0x7e) {
						i++
					}
					continue
				}
				if next == ']' {
					i += 2
					for i < len(runes) {
						if runes[i] == 0x07 {
							break
						}
						if runes[i] == 0x1b && i+1 < len(runes) && runes[i+1] == '\\' {
							i++
							break
						}
						i++
					}
					continue
				}
				i++
			}
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteByte(' ')
			}
			continue
		}
		if r == 0x061c || r == 0x200e || r == 0x200f ||
			(r >= 0x202a && r <= 0x202e) ||
			(r >= 0x2066 && r <= 0x2069) ||
			r == 0x2028 || r == 0x2029 {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func writeJSON(w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := w.Write(escapeJSONDisplayControls(buf.Bytes()))
	return err
}

func fallbackDash(s string) string {
	c := sanitizeText(strings.TrimSpace(s))
	if c == "" {
		return "-"
	}
	return c
}

func formatEUR(v *float64) string {
	if v == nil {
		return "N/D"
	}
	return fmt.Sprintf("%.2f EUR", *v)
}

func formatBoolShort(v *bool) string {
	if v == nil {
		return "-"
	}
	if *v {
		return "Yes"
	}
	return "No"
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}

func renderElectricityHuman(w io.Writer, res *cnmc.ElectricityComparisonResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "CNMC Electricity Comparison — CP %s | %s | P1=%.2f kW P2=%.2f kW | %d kWh/yr (P1=%d P2=%d P3=%d)\n",
		sanitizeText(res.Query.PostalCode),
		sanitizeText(res.Query.Tariff),
		res.Query.PowerP1KW,
		res.Query.PowerP2KW,
		res.Query.ConsumptionAnnualKWh,
		res.Query.ConsumptionP1KWh,
		res.Query.ConsumptionP2KWh,
		res.Query.ConsumptionP3KWh,
	)
	fmt.Fprintf(&buf, "Showing %d of %d matching (%d upstream; offset=%d)\n",
		res.Count, res.TotalMatching, res.UpstreamTotal, res.Offset)
	if len(res.Offers) == 0 {
		fmt.Fprintln(&buf, "No electricity offers match the current filters.")
	} else {
		fmt.Fprintf(&buf, "%-12s  %-12s  %-6s  %-5s  %-5s  %-26s  %s\n",
			"YEAR 1", "YEAR 2", "TYPE", "GREEN", "PEN.", "SUPPLIER", "OFFER")
		for _, o := range res.Offers {
			fmt.Fprintf(&buf, "%-12s  %-12s  %-6s  %-5s  %-5s  %-26s  %s\n",
				formatEUR(o.FirstYearEUR),
				formatEUR(o.SecondYearEUR),
				truncate(fallbackDash(o.ElectricityType), 6),
				formatBoolShort(o.GreenEnergy),
				formatBoolShort(o.HasPenalty),
				truncate(fallbackDash(o.Supplier), 26),
				truncate(sanitizeText(o.OfferName), 44),
			)
		}
	}
	for _, note := range res.Notes {
		fmt.Fprintf(&buf, "Note: %s\n", sanitizeText(note))
	}
	fmt.Fprintf(&buf, "Source: %s (%s)\n", sanitizeText(res.Source.Attribution), sanitizeText(res.Source.License))
	_, err := w.Write(buf.Bytes())
	return err
}

func renderGasHuman(w io.Writer, res *cnmc.GasComparisonResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "CNMC Gas Comparison — CP %s | %s | %d kWh/yr\n",
		sanitizeText(res.Query.PostalCode),
		sanitizeText(res.Query.Tariff),
		res.Query.ConsumptionAnnualKWh,
	)
	fmt.Fprintf(&buf, "Showing %d of %d matching (%d upstream; offset=%d)\n",
		res.Count, res.TotalMatching, res.UpstreamTotal, res.Offset)
	if len(res.Offers) == 0 {
		fmt.Fprintln(&buf, "No gas offers match the current filters.")
	} else {
		fmt.Fprintf(&buf, "%-12s  %-12s  %-6s  %-5s  %-28s  %s\n",
			"YEAR 1", "YEAR 2", "TYPE", "PEN.", "SUPPLIER", "OFFER")
		for _, o := range res.Offers {
			fmt.Fprintf(&buf, "%-12s  %-12s  %-6s  %-5s  %-28s  %s\n",
				formatEUR(o.FirstYearEUR),
				formatEUR(o.SecondYearEUR),
				truncate(fallbackDash(o.GasType), 6),
				formatBoolShort(o.HasPenalty),
				truncate(fallbackDash(o.Supplier), 28),
				truncate(sanitizeText(o.OfferName), 44),
			)
		}
	}
	for _, note := range res.Notes {
		fmt.Fprintf(&buf, "Note: %s\n", sanitizeText(note))
	}
	fmt.Fprintf(&buf, "Source: %s (%s)\n", sanitizeText(res.Source.Attribution), sanitizeText(res.Source.License))
	_, err := w.Write(buf.Bytes())
	return err
}

func renderOffersHuman(w io.Writer, res *cnmc.OffersResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "CNMC Active Offers Catalog — %s (showing %d of %d matching, %d upstream; offset=%d)\n",
		sanitizeText(res.Date), res.Count, res.TotalMatching, res.UpstreamTotal, res.Offset)
	if len(res.Offers) == 0 {
		fmt.Fprintln(&buf, "No catalog offers match the current filters.")
	} else {
		fmt.Fprintf(&buf, "%-11s  %-8s  %-20s  %-38s  %s\n",
			"TYPE", "STATUS", "COMPANY/BRAND", "OFFER", "URL")
		for _, o := range res.Offers {
			issuer := o.Company
			if issuer == "" {
				issuer = o.Brand
			}
			fmt.Fprintf(&buf, "%-11s  %-8s  %-20s  %-38s  %s\n",
				truncate(fallbackDash(o.OfferType), 11),
				truncate(fallbackDash(o.Status), 8),
				truncate(fallbackDash(issuer), 20),
				truncate(sanitizeText(o.OfferName), 38),
				truncate(fallbackDash(o.OfferURL), 42),
			)
		}
	}
	for _, note := range res.Notes {
		fmt.Fprintf(&buf, "Note: %s\n", sanitizeText(note))
	}
	fmt.Fprintf(&buf, "Source: %s (%s)\n", sanitizeText(res.Source.Attribution), sanitizeText(res.Source.License))
	_, err := w.Write(buf.Bytes())
	return err
}

func renderParamsHuman(w io.Writer, res *cnmc.ParamsResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "CNMC Regulatory Parameters — %s (showing %d of %d matching, %d upstream; offset=%d)\n",
		sanitizeText(res.Date), res.Count, res.TotalMatching, res.UpstreamTotal, res.Offset)
	if len(res.Params) == 0 {
		fmt.Fprintln(&buf, "No regulatory parameters match the current filters.")
	} else {
		fmt.Fprintf(&buf, "%-18s  %-34s  %-22s  %s\n", "GROUP", "NAME", "VALUE", "PARSED")
		for _, p := range res.Params {
			parsed := "-"
			if p.ValueNumeric != nil {
				parsed = fmt.Sprintf("%g", *p.ValueNumeric)
			}
			fmt.Fprintf(&buf, "%-18s  %-34s  %-22s  %s\n",
				truncate(fallbackDash(p.Group), 18),
				truncate(sanitizeText(p.Name), 34),
				truncate(fallbackDash(p.ValueRaw), 22),
				parsed,
			)
		}
	}
	fmt.Fprintf(&buf, "Source: %s (%s)\n", sanitizeText(res.Source.Attribution), sanitizeText(res.Source.License))
	_, err := w.Write(buf.Bytes())
	return err
}

func renderPVPCDateHuman(w io.Writer, res *cnmc.PVPCDateResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Latest CNMC PVPC Price Date: %s\n", sanitizeText(res.LatestDate))
	fmt.Fprintf(&buf, "Source: %s (%s)\n", sanitizeText(res.Source.Attribution), sanitizeText(res.Source.License))
	_, err := w.Write(buf.Bytes())
	return err
}

func renderProvincesHuman(w io.Writer, res *cnmc.ProvincesResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "CNMC Spanish Provinces (showing %d of %d)\n", res.Count, res.Total)
	if len(res.Provinces) == 0 {
		fmt.Fprintln(&buf, "No provinces match the current filter.")
	} else {
		fmt.Fprintf(&buf, "%-6s  %-8s  %s\n", "PREFIX", "CP", "PROVINCE")
		for _, p := range res.Provinces {
			fmt.Fprintf(&buf, "%-6s  %-8s  %s\n",
				sanitizeText(p.PostalCodePrefix),
				sanitizeText(p.PostalCode),
				sanitizeText(p.Name),
			)
		}
	}
	fmt.Fprintf(&buf, "Source: %s (%s)\n", sanitizeText(res.Source.Attribution), sanitizeText(res.Source.License))
	_, err := w.Write(buf.Bytes())
	return err
}
