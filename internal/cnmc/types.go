package cnmc

import (
	"bytes"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// SourceProvider identifies the official Spanish energy market regulator.
	SourceProvider = "CNMC (Comisión Nacional de los Mercados y la Competencia)"
	// SourceLicense is the CNMC OpenAPI v3 documented open data license (/APIPublica/*).
	SourceLicense = "CC BY-SA 4.0"
	// SourceLicensePublicWeb qualifies licensing for public web comparator endpoints not listed in /api/v3/api-docs.
	SourceLicensePublicWeb = "CNMC public web comparator (CC BY-SA 4.0 is documented in /api/v3/api-docs for /APIPublica/*; verify CNMC portal terms for /publico/*)"
	// SourceAttributionText is the required CNMC attribution string.
	SourceAttributionText = "CNMC, Comparador de Ofertas de Energía (https://comparador.cnmc.gob.es)"
	// SourcePortalURL is the public comparator portal URL.
	SourcePortalURL = "https://comparador.cnmc.gob.es"

	// EndpointTypeOpenAPI denotes documented CNMC OpenAPI 3.0.1 endpoints (/api/v3/api-docs).
	EndpointTypeOpenAPI = "openapi_v3"
	// EndpointTypePublicWeb denotes public unauthenticated JSON endpoints powering CNMC's web comparator.
	EndpointTypePublicWeb = "public_web"

	// TransportLocalLoopbackOverride marks responses obtained via a loopback test override without exposing its URL.
	TransportLocalLoopbackOverride = "local_loopback_override"

	// PriceBasisHistoricalTrailing12M identifies retrospective trailing 12-month reference rows (e.g. historical PVPC).
	PriceBasisHistoricalTrailing12M = "historical_trailing_12m"
	// PriceBasisProspectiveRegulated identifies forward regulated comparator rows (e.g. prospective PVPC/COR or TUR).
	PriceBasisProspectiveRegulated = "prospective_regulated"
	// PriceBasisProspectiveCommercial identifies forward free-market commercial offers.
	PriceBasisProspectiveCommercial = "prospective_commercial"

	// PVPCSecondYearNote clarifies when an upstream historical PVPC row reports 0 for second-year cost.
	PVPCSecondYearNote = "Historical PVPC reference reflects trailing 12-month prices; upstream reported second_year_eur as 0 for this historical row (not a forward year-2 quote)."
	// PVPCRegulatedEligibilityNote clarifies that returned regulated rows do not establish statutory eligibility.
	PVPCRegulatedEligibilityNote = "Regulated PVPC/COR rows returned by CNMC do not establish consumer eligibility; statutory requirements (including <= 10 kW contracted power in every period) must be verified independently."
	// NullCompanyNote clarifies honest omission when upstream /APIPublica/ofertas sends null company fields.
	NullCompanyNote = "Upstream /APIPublica/ofertas frequently omits nombreEmpresa (null) and nombreMarca (null); absent values are omitted rather than fabricated."
)

// ValidElectricityTariffs lists canonical electricity access tariff codes supported by the comparator.
var ValidElectricityTariffs = []string{"2.0TD"}

// ValidGasTariffs lists canonical gas access tariff codes supported by the comparator.
var ValidGasTariffs = []string{"RL.1", "RL.2", "RL.3"}

// ValidOfferTypes lists canonical supply-type filters for /APIPublica/ofertas.
var ValidOfferTypes = []string{"electricity", "gas", "combined"}

// SourceAttribution provides transparent provenance and endpoint-scoped attribution metadata.
type SourceAttribution struct {
	Provider     string `json:"provider"`
	Dataset      string `json:"dataset"`
	Endpoint     string `json:"endpoint"`
	EndpointType string `json:"endpoint_type"`
	License      string `json:"license"`
	Attribution  string `json:"attribution"`
	URL          string `json:"url"`
	Transport    string `json:"transport,omitempty"`
}

func makeSource(dataset, endpoint, endpointType string, isLoopback bool) SourceAttribution {
	license := SourceLicense
	if endpointType == EndpointTypePublicWeb {
		license = SourceLicensePublicWeb
	}
	transport := ""
	if isLoopback {
		transport = TransportLocalLoopbackOverride
	}
	return SourceAttribution{
		Provider:     SourceProvider,
		Dataset:      dataset,
		Endpoint:     endpoint,
		EndpointType: endpointType,
		License:      license,
		Attribution:  SourceAttributionText,
		URL:          SourcePortalURL,
		Transport:    transport,
	}
}

// ElectricityOptions configures a CNMC electricity offer comparison query.
type ElectricityOptions struct {
	PostalCode        string
	Tariff            string   // "2.0TD" (default, maps to tarifa=4)
	PowerKW           float64  // Default contracted power in kW (0.1..15.0) when P1/P2 not individually set
	PowerSet          bool     // True when caller explicitly provided PowerKW
	PowerP1KW         *float64 // Optional peak power override (0.1..15.0)
	PowerP2KW         *float64 // Optional valley power override (0.1..15.0)
	ConsumptionKWh    int      // Annual consumption in kWh (default 2600 when explicit P1/P2/P3 are omitted)
	ConsumptionSet    bool     // True when caller explicitly provided annual ConsumptionKWh
	ConsumptionP1KWh  *int     // Optional peak period consumption (kWh)
	ConsumptionP2KWh  *int     // Optional flat period consumption (kWh)
	ConsumptionP3KWh  *int     // Optional valley period consumption (kWh)
	Home              bool     // vivienda=true (residential dwelling)
	IncludeServices   bool     // false -> serviciosAdicionales=1, true -> serviciosAdicionales=2
	IncludePermanence bool     // false -> permanencia=1, true -> permanencia=2
	GreenOnly         bool     // Client-side filter: verde == true
	Limit             int      // 0 = all matching after offset; max 500
	Offset            int      // 0..10000
}

// ElectricityQueryEcho records the exact normalized parameters sent to CNMC.
type ElectricityQueryEcho struct {
	PostalCode           string  `json:"postal_code"`
	Tariff               string  `json:"tariff"`
	TariffCode           int     `json:"tariff_code"`
	PowerMaxKW           float64 `json:"power_max_kw"`
	PowerP1KW            float64 `json:"power_p1_kw"`
	PowerP2KW            float64 `json:"power_p2_kw"`
	ConsumptionAnnualKWh int     `json:"consumption_annual_kwh"`
	ConsumptionP1KWh     int     `json:"consumption_p1_kwh"`
	ConsumptionP2KWh     int     `json:"consumption_p2_kwh"`
	ConsumptionP3KWh     int     `json:"consumption_p3_kwh"`
	ConsumptionSplitMode string  `json:"consumption_split_mode"`
	Home                 bool    `json:"home"`
	IncludeServices      bool    `json:"include_services"`
	IncludePermanence    bool    `json:"include_permanence"`
	GreenOnly            bool    `json:"green_only"`
}

// EffectiveConsumptionEcho captures period consumption values echoed back by CNMC's comparator.
type EffectiveConsumptionEcho struct {
	P1KWh     *float64 `json:"p1_kwh,omitempty"`
	P2KWh     *float64 `json:"p2_kwh,omitempty"`
	P3KWh     *float64 `json:"p3_kwh,omitempty"`
	AnnualKWh *float64 `json:"annual_kwh,omitempty"`
}

// GasOptions configures a CNMC natural gas offer comparison query.
type GasOptions struct {
	PostalCode        string
	Tariff            string // Optional: RL.1, RL.2, RL.3 (auto-selected from consumption if omitted)
	ConsumptionKWh    int    // Annual consumption in kWh (default 6000)
	Home              bool   // vivienda=true
	IncludeServices   bool   // false -> serviciosAdicionales=1, true -> serviciosAdicionales=2
	IncludePermanence bool   // false -> permanencia=1, true -> permanencia=2
	Limit             int    // 0 = all matching after offset; max 500
	Offset            int    // 0..10000
}

// GasQueryEcho records the exact normalized parameters sent to CNMC.
type GasQueryEcho struct {
	PostalCode           string `json:"postal_code"`
	Tariff               string `json:"tariff"`
	TariffCode           int    `json:"tariff_code"`
	TariffSelectionMode  string `json:"tariff_selection_mode"`
	ConsumptionAnnualKWh int    `json:"consumption_annual_kwh"`
	Home                 bool   `json:"home"`
	IncludeServices      bool   `json:"include_services"`
	IncludePermanence    bool   `json:"include_permanence"`
}

// ComparatorOffer represents one ranked offer from CNMC's electricity or gas comparator.
type ComparatorOffer struct {
	ID                     *int     `json:"id,omitempty"`
	HistoryID              *int     `json:"history_id,omitempty"`
	SupplierID             *int     `json:"supplier_id,omitempty"`
	Supplier               string   `json:"supplier,omitempty"`
	OfferName              string   `json:"offer_name"`
	ElectricityType        string   `json:"electricity_type,omitempty"`
	GasType                string   `json:"gas_type,omitempty"`
	PriceBasis             string   `json:"price_basis,omitempty"`
	FirstYearEUR           *float64 `json:"first_year_eur,omitempty"`
	SecondYearEUR          *float64 `json:"second_year_eur,omitempty"`
	Validity               string   `json:"validity,omitempty"`
	AdditionalServices     *bool    `json:"additional_services,omitempty"`
	AdditionalServicesType string   `json:"additional_services_type,omitempty"`
	HasPenalty             *bool    `json:"has_penalty,omitempty"`
	EstimatedPenaltyEUR    *float64 `json:"estimated_penalty_eur,omitempty"`
	GreenEnergy            *bool    `json:"green_energy,omitempty"`
	SinglePeriod           string   `json:"single_period,omitempty"`
	TariffCode             *int     `json:"tariff_code,omitempty"`
	SelfConsumption        *bool    `json:"self_consumption,omitempty"`
	RevisionType           *int     `json:"revision_type,omitempty"`
}

// ElectricityComparisonResult is the normalized response for `CompareElectricity`.
type ElectricityComparisonResult struct {
	Query                ElectricityQueryEcho      `json:"query"`
	EffectiveConsumption *EffectiveConsumptionEcho `json:"effective_consumption,omitempty"`
	UpstreamTotal        int                       `json:"upstream_total"`
	DiscardedRows        int                       `json:"discarded_rows"`
	TotalMatching        int                       `json:"total_matching"`
	Offset               int                       `json:"offset"`
	Limit                int                       `json:"limit"`
	Count                int                       `json:"count"`
	Offers               []ComparatorOffer         `json:"offers"`
	HistoricalReferences []ComparatorOffer         `json:"historical_references,omitempty"`
	UpstreamWarnings     []string                  `json:"upstream_warnings,omitempty"`
	Warnings             []string                  `json:"warnings,omitempty"`
	Notes                []string                  `json:"notes,omitempty"`
	Source               SourceAttribution         `json:"source"`
}

// GasComparisonResult is the normalized response for `CompareGas`.
type GasComparisonResult struct {
	Query            GasQueryEcho      `json:"query"`
	UpstreamTotal    int               `json:"upstream_total"`
	DiscardedRows    int               `json:"discarded_rows"`
	TotalMatching    int               `json:"total_matching"`
	Offset           int               `json:"offset"`
	Limit            int               `json:"limit"`
	Count            int               `json:"count"`
	Offers           []ComparatorOffer `json:"offers"`
	UpstreamWarnings []string          `json:"upstream_warnings,omitempty"`
	Warnings         []string          `json:"warnings,omitempty"`
	Notes            []string          `json:"notes,omitempty"`
	Source           SourceAttribution `json:"source"`
}

// OffersOptions configures a CNMC OpenAPI public offers catalog query (`/APIPublica/ofertas`).
type OffersOptions struct {
	Date         string // Optional YYYY-MM-DD or dd/MM/yyyy (defaults to today in Europe/Madrid)
	Type         string // Optional: electricity, gas, combined
	Query        string // Optional accent-insensitive text filter
	GreenOnly    bool   // Filter to offers with electricity.green_energy == true
	NoPermanence bool   // Filter to offers with explicit permanence == false
	Limit        int    // 0 = all matching after offset; max 5000
	Offset       int    // 0..100000
}

// PublicOfferElectricity captures electricity-specific terms in `/APIPublica/ofertas`.
type PublicOfferElectricity struct {
	MinPowerKW        *float64 `json:"min_power_kw,omitempty"`
	MaxPowerKW        *float64 `json:"max_power_kw,omitempty"`
	MinConsumptionKWh *float64 `json:"min_consumption_kwh,omitempty"`
	MaxConsumptionKWh *float64 `json:"max_consumption_kwh,omitempty"`
	GreenEnergy       *bool    `json:"green_energy,omitempty"`
	PlanType          string   `json:"plan_type,omitempty"`
	Permanence        *bool    `json:"permanence,omitempty"`
}

// PublicOfferGas captures gas-specific terms in `/APIPublica/ofertas`.
type PublicOfferGas struct {
	MinConsumptionKWh *float64 `json:"min_consumption_kwh,omitempty"`
	MaxConsumptionKWh *float64 `json:"max_consumption_kwh,omitempty"`
	PlanType          string   `json:"plan_type,omitempty"`
	Permanence        *bool    `json:"permanence,omitempty"`
	PermanenceMaxEUR  *float64 `json:"permanence_max_eur,omitempty"`
}

// PublicOffer represents one normalized offer from OpenAPI `/APIPublica/ofertas`.
// Company and Brand are omitted when upstream sends null/empty rather than fabricated.
type PublicOffer struct {
	Company            string                  `json:"company,omitempty"`
	Brand              string                  `json:"brand,omitempty"`
	OfferName          string                  `json:"offer_name"`
	OfferType          string                  `json:"offer_type"`
	OfferTypeRaw       string                  `json:"offer_type_raw,omitempty"`
	Status             string                  `json:"status,omitempty"`
	Territory          string                  `json:"territory,omitempty"`
	ValidFrom          string                  `json:"valid_from,omitempty"`
	ValidTo            string                  `json:"valid_to,omitempty"`
	Description        string                  `json:"description,omitempty"`
	PriceRevisionInfo  string                  `json:"price_revision_info,omitempty"`
	OfferURL           string                  `json:"offer_url,omitempty"`
	ContractURL        string                  `json:"contract_url,omitempty"`
	MandatoryServices  *bool                   `json:"mandatory_services,omitempty"`
	Eligibility        string                  `json:"eligibility,omitempty"`
	PeriodCount        int                     `json:"period_count,omitempty"`
	ElectricityDetails *PublicOfferElectricity `json:"electricity_details,omitempty"`
	GasDetails         *PublicOfferGas         `json:"gas_details,omitempty"`
}

// OffersResult is the normalized response for `ListOffers`.
type OffersResult struct {
	Date          string            `json:"date"`
	QueryDate     string            `json:"query_date"`
	TypeFilter    string            `json:"type_filter,omitempty"`
	Query         string            `json:"query,omitempty"`
	UpstreamTotal int               `json:"upstream_total"`
	DiscardedRows int               `json:"discarded_rows"`
	TotalMatching int               `json:"total_matching"`
	Offset        int               `json:"offset"`
	Limit         int               `json:"limit"`
	Count         int               `json:"count"`
	Offers        []PublicOffer     `json:"offers"`
	Warnings      []string          `json:"warnings,omitempty"`
	Notes         []string          `json:"notes,omitempty"`
	Source        SourceAttribution `json:"source"`
}

// ParamsOptions configures a CNMC OpenAPI regulatory parameters query (`/APIPublica/parametros`).
type ParamsOptions struct {
	Date   string // Optional YYYY-MM-DD or dd/MM/yyyy (defaults to today in Europe/Madrid)
	Group  string // Optional accent-insensitive filter on grupo
	Query  string // Optional accent-insensitive filter on nombre, grupo, valor
	Limit  int    // 0 = all matching after offset; max 5000
	Offset int    // 0..100000
}

// RegulatoryParam represents one regulatory parameter from OpenAPI `/APIPublica/parametros`.
type RegulatoryParam struct {
	Group        string   `json:"group,omitempty"`
	Name         string   `json:"name"`
	ValueRaw     *string  `json:"value_raw,omitempty"`
	ValueNumeric *float64 `json:"value_numeric,omitempty"`
	StartDate    string   `json:"start_date,omitempty"`
	EndDate      string   `json:"end_date,omitempty"`
}

// ParamsResult is the normalized response for `ListParams`.
type ParamsResult struct {
	Date          string            `json:"date"`
	QueryDate     string            `json:"query_date"`
	GroupFilter   string            `json:"group_filter,omitempty"`
	Query         string            `json:"query,omitempty"`
	UpstreamTotal int               `json:"upstream_total"`
	DiscardedRows int               `json:"discarded_rows"`
	TotalMatching int               `json:"total_matching"`
	Offset        int               `json:"offset"`
	Limit         int               `json:"limit"`
	Count         int               `json:"count"`
	Params        []RegulatoryParam `json:"params"`
	Warnings      []string          `json:"warnings,omitempty"`
	Source        SourceAttribution `json:"source"`
}

// PVPCDateResult is the normalized response for `LatestPVPCDate`.
type PVPCDateResult struct {
	LatestDate string            `json:"latest_date"`
	Source     SourceAttribution `json:"source"`
}

// Province represents one Spanish province entry from `/publico/provincias`.
type Province struct {
	PostalCode       string `json:"postal_code"`
	PostalCodePrefix string `json:"postal_code_prefix"`
	Name             string `json:"name"`
}

// ProvincesResult is the normalized response for `ListProvinces`.
type ProvincesResult struct {
	Query     string            `json:"query,omitempty"`
	Total     int               `json:"total"`
	Count     int               `json:"count"`
	Provinces []Province        `json:"provinces"`
	Source    SourceAttribution `json:"source"`
}

// ConsumptionProfile represents one standard consumption profile from `/publico/listadoPerfiles`.
type ConsumptionProfile struct {
	ID                *int     `json:"id,omitempty"`
	Name              string   `json:"name"`
	Description       string   `json:"description,omitempty"`
	AnnualConsumption *float64 `json:"annual_consumption,omitempty"`
}

// ProfilesResult is the normalized response for `ListProfiles`.
type ProfilesResult struct {
	Count    int                  `json:"count"`
	Profiles []ConsumptionProfile `json:"profiles"`
	Source   SourceAttribution    `json:"source"`
}

// ValidationError signals invalid caller arguments (CLI exit 2, MCP -32602).
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

// NotFoundError signals that CNMC returned no data matching a lookup (CLI exit 3).
type NotFoundError struct {
	Message string
}

func (e *NotFoundError) Error() string { return e.Message }

// UpstreamError signals network, HTTP, rate-limit, redirect, or malformed upstream failures (CLI exit 1).
type UpstreamError struct {
	StatusCode int
	Blocked    bool
	RetryAfter string
	Message    string
}

func (e *UpstreamError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Blocked {
		return fmt.Sprintf("upstream rate-limited or blocked request (HTTP %d)", e.StatusCode)
	}
	return fmt.Sprintf("upstream error (HTTP %d)", e.StatusCode)
}

// ParseExactJSONInt64 validates strict RFC 8259 JSON number grammar and parses an exact
// int64 without float64 precision loss, underflow-to-zero, or overflow wrap.
func ParseExactJSONInt64(trimmed []byte) (int64, error) {
	if len(trimmed) == 0 || len(trimmed) > 64 {
		return 0, fmt.Errorf("invalid integer token")
	}
	if !isStrictJSONNumber(trimmed) {
		return 0, fmt.Errorf("expected valid JSON number")
	}
	if !bytes.ContainsAny(trimmed, ".eE") {
		v, err := strconv.ParseInt(string(trimmed), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("integer out of range")
		}
		return v, nil
	}
	s := string(trimmed)
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		exp, err := strconv.Atoi(s[idx+1:])
		if err != nil || exp > 30 || exp < -30 {
			return 0, fmt.Errorf("integer exponent out of supported range")
		}
	}
	rat, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, fmt.Errorf("invalid numeric token")
	}
	if !rat.IsInt() {
		return 0, fmt.Errorf("number is not an integer")
	}
	num := rat.Num()
	if !num.IsInt64() {
		return 0, fmt.Errorf("integer out of int64 range")
	}
	return num.Int64(), nil
}

// ParseBoundedJSONDecimal validates strict RFC 8259 JSON number grammar, enforces bounded
// token length (<= 64 bytes) and decimal exponent ([-30, +30]), rejects nonzero underflow
// to float64 zero, and returns both the exact *big.Rat and the float64 value.
func ParseBoundedJSONDecimal(trimmed []byte) (*big.Rat, float64, error) {
	if len(trimmed) == 0 || len(trimmed) > 64 {
		return nil, 0, fmt.Errorf("invalid number token")
	}
	if !isStrictJSONNumber(trimmed) {
		return nil, 0, fmt.Errorf("expected valid JSON number")
	}
	s := string(trimmed)
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		exp, err := strconv.Atoi(s[idx+1:])
		if err != nil || exp > 30 || exp < -30 {
			return nil, 0, fmt.Errorf("number exponent out of supported range")
		}
	}
	rat, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, 0, fmt.Errorf("invalid numeric token")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, 0, fmt.Errorf("number out of finite range")
	}
	if rat.Sign() != 0 && v == 0 {
		return nil, 0, fmt.Errorf("nonzero number underflows finite precision")
	}
	if v == 0 {
		v = 0
	}
	return rat, v, nil
}

// HasUnpairedSurrogateEscape reports whether valid JSON bytes contain any string literal
// with an unpaired UTF-16 surrogate escape (\uD800..\uDFFF without a valid high+low pair).
func HasUnpairedSurrogateEscape(raw []byte) bool {
	inStr := false
	n := len(raw)
	for i := 0; i < n; i++ {
		c := raw[i]
		if !inStr {
			if c == '"' {
				inStr = true
			}
			continue
		}
		if c == '"' {
			inStr = false
			continue
		}
		if c != '\\' {
			continue
		}
		if i+1 >= n {
			return false
		}
		next := raw[i+1]
		if next != 'u' {
			i++
			continue
		}
		if i+6 > n {
			return false
		}
		u1, ok := parseHex4(raw[i+2 : i+6])
		if !ok {
			i++
			continue
		}
		if u1 >= 0xD800 && u1 <= 0xDBFF {
			if i+12 > n || raw[i+6] != '\\' || raw[i+7] != 'u' {
				return true
			}
			u2, ok2 := parseHex4(raw[i+8 : i+12])
			if !ok2 || u2 < 0xDC00 || u2 > 0xDFFF {
				return true
			}
			i += 11
			continue
		}
		if u1 >= 0xDC00 && u1 <= 0xDFFF {
			return true
		}
		i += 5
	}
	return false
}

func parseHex4(b []byte) (uint16, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var v uint16
	for i := 0; i < 4; i++ {
		c := b[i]
		var d uint16
		switch {
		case c >= '0' && c <= '9':
			d = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint16(c-'A') + 10
		default:
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}

// EscapeJSONDisplayControls escapes DEL, C1 controls (including U+009B CSI), Unicode BiDi
// controls (U+061C, U+200E, U+200F, U+202A..U+202E, U+2066..U+2069), and line/paragraph
// separators (U+2028, U+2029) as RFC 8259 \uXXXX escapes while preserving parsed JSON values.
func EscapeJSONDisplayControls(raw []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if shouldEscapeDisplayRune(r) {
			fmt.Fprintf(&out, "\\u%04x", r)
		} else {
			out.Write(raw[i : i+size])
		}
		i += size
	}
	return out.Bytes()
}

func shouldEscapeDisplayRune(r rune) bool {
	return r == 0x7f ||
		(r >= 0x80 && r <= 0x9f) ||
		r == 0x061c ||
		r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) ||
		(r >= 0x2066 && r <= 0x2069) ||
		r == 0x2028 || r == 0x2029
}

// isStrictJSONNumber checks RFC 8259 §6 number grammar.
func isStrictJSONNumber(b []byte) bool {
	i := 0
	n := len(b)
	if i < n && b[i] == '-' {
		i++
	}
	if i >= n {
		return false
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		i++
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < n && b[i] == '.' {
		i++
		if i >= n || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < n && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= n || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i == n
}
