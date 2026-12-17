package cnmc

import (
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	DefaultElectricityPowerKW     = 3.5
	DefaultElectricityConsumption = 2600
	DefaultGasConsumption         = 6000
	DefaultComparatorLimit        = 20
	DefaultCatalogLimit           = 20
	DefaultParamsLimit            = 50
	MaxComparatorLimit            = 500
	MaxComparatorOffset           = 10000
	MaxCatalogLimit               = 5000
	MaxCatalogOffset              = 100000
	MaxQueryLength                = 200
	MinPowerKW                    = 0.1
	MaxPower20TDKW                = 15.0
	MinConsumptionKWh             = 1
	MaxElectricityConsumptionKWh  = 100000
	MaxGasConsumptionKWh          = 50000
	MinCalendarYear               = 2000
	MaxCalendarYear               = 2100
	elecSplitModeEstimated        = "estimated_cnmc_20td_28.6_24.6_46.8"
	elecSplitModeExplicit         = "explicit"
	gasTariffModeAuto             = "auto_from_consumption"
	gasTariffModeExplicit         = "explicit"
)

var (
	minPowerRat = big.NewRat(1, 10) // exact 0.1 kW
	maxPowerRat = big.NewRat(15, 1) // exact 15.0 kW
)

// HasInvalidInputText reports whether s contains invalid UTF-8, any Unicode control character
// (C0, DEL, C1 including CSI U+009B), Unicode BiDi formatting controls, or line/paragraph separators.
func HasInvalidInputText(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
		if r == 0x061c || r == 0x200e || r == 0x200f ||
			(r >= 0x202a && r <= 0x202e) ||
			(r >= 0x2066 && r <= 0x2069) ||
			r == 0x2028 || r == 0x2029 {
			return true
		}
	}
	return false
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ValidatePostalCode validates a Spanish 5-digit postal code strictly within 01001..52999.
func ValidatePostalCode(raw string) (string, error) {
	if HasInvalidInputText(raw) {
		return "", &ValidationError{Message: "invalid postal code: must be valid UTF-8 without control characters"}
	}
	s := strings.TrimSpace(raw)
	if len(s) != 5 || !isAllASCIIDigits(s) {
		return "", &ValidationError{Message: fmt.Sprintf("invalid postal code %q: expected 5-digit Spanish postal code (01001-52999)", raw)}
	}
	prov, _ := strconv.Atoi(s[:2])
	local, _ := strconv.Atoi(s[2:])
	if prov < 1 || prov > 52 || local < 1 || local > 999 {
		return "", &ValidationError{Message: fmt.Sprintf("invalid postal code %q: must be a Spanish postal code between 01001 and 52999", raw)}
	}
	return s, nil
}

// NormalizeDate parses an optional date string in YYYY-MM-DD or dd/MM/yyyy format
// (defaulting to now in Europe/Madrid when empty) and returns (isoDate, cnmcDate, error).
func NormalizeDate(raw string, now time.Time) (string, string, error) {
	if HasInvalidInputText(raw) {
		return "", "", &ValidationError{Message: "invalid date: must be valid UTF-8 without control characters"}
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		loc, err := time.LoadLocation("Europe/Madrid")
		if err != nil {
			loc = time.UTC
		}
		t := now.In(loc)
		return t.Format("2006-01-02"), t.Format("02/01/2006"), nil
	}

	var parsed time.Time
	var err error
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		parsed, err = time.Parse("2006-01-02", s)
		if err != nil || parsed.Format("2006-01-02") != s {
			return "", "", &ValidationError{Message: fmt.Sprintf("invalid date %q: expected a valid calendar date in YYYY-MM-DD or dd/MM/yyyy format", raw)}
		}
	} else if len(s) == 10 && s[2] == '/' && s[5] == '/' {
		parsed, err = time.Parse("02/01/2006", s)
		if err != nil || parsed.Format("02/01/2006") != s {
			return "", "", &ValidationError{Message: fmt.Sprintf("invalid date %q: expected a valid calendar date in YYYY-MM-DD or dd/MM/yyyy format", raw)}
		}
	} else {
		return "", "", &ValidationError{Message: fmt.Sprintf("invalid date %q: expected YYYY-MM-DD or dd/MM/yyyy", raw)}
	}

	if parsed.Year() < MinCalendarYear || parsed.Year() > MaxCalendarYear {
		return "", "", &ValidationError{Message: fmt.Sprintf("invalid date %q: year must be between %d and %d", raw, MinCalendarYear, MaxCalendarYear)}
	}
	return parsed.Format("2006-01-02"), parsed.Format("02/01/2006"), nil
}

// NormalizeElectricityTariff canonicalizes an electricity access tariff and returns (canonicalLabel, cnmcCode, error).
func NormalizeElectricityTariff(raw string) (string, int, error) {
	if HasInvalidInputText(raw) {
		return "", 0, &ValidationError{Message: "invalid tariff: must be valid UTF-8 without control characters"}
	}
	t := strings.ToUpper(strings.TrimSpace(raw))
	switch t {
	case "", "2.0TD", "20TD", "4":
		return "2.0TD", 4, nil
	default:
		return "", 0, &ValidationError{Message: fmt.Sprintf("invalid electricity tariff %q: supported tariff is 2.0TD (CNMC code 4)", raw)}
	}
}

// GasBandForConsumption returns the canonical Spanish gas access tariff (RL.1..RL.3)
// and CNMC code for an annual consumption within the supported RL.1-RL.3 scope (1..50000 kWh/year).
func GasBandForConsumption(consumptionKWh int) (string, int, error) {
	if consumptionKWh < MinConsumptionKWh || consumptionKWh > MaxGasConsumptionKWh {
		return "", 0, &ValidationError{Message: fmt.Sprintf("invalid consumption %d: supported RL.1-RL.3 gas scope is %d..%d kWh/year (higher bands RL.4/RL.5 are outside supported scope)", consumptionKWh, MinConsumptionKWh, MaxGasConsumptionKWh)}
	}
	switch {
	case consumptionKWh <= 5000:
		return "RL.1", 1, nil
	case consumptionKWh <= 15000:
		return "RL.2", 2, nil
	default:
		return "RL.3", 3, nil
	}
}

// NormalizeGasTariff canonicalizes a gas access tariff and returns (canonicalLabel, cnmcCode, mode, error).
// When raw is empty, the tariff is selected automatically from consumptionKWh (<=5000: RL.1, <=15000: RL.2, <=50000: RL.3).
// When raw is explicitly provided, it must be compatible with the consumption band.
func NormalizeGasTariff(raw string, consumptionKWh int) (string, int, string, error) {
	if HasInvalidInputText(raw) {
		return "", 0, "", &ValidationError{Message: "invalid tariff: must be valid UTF-8 without control characters"}
	}
	expectedLabel, expectedCode, err := GasBandForConsumption(consumptionKWh)
	if err != nil {
		return "", 0, "", err
	}
	t := strings.ToUpper(strings.TrimSpace(raw))
	if t == "" {
		return expectedLabel, expectedCode, gasTariffModeAuto, nil
	}
	var label string
	var code int
	switch t {
	case "RL.1", "RL1", "1":
		label, code = "RL.1", 1
	case "RL.2", "RL2", "2":
		label, code = "RL.2", 2
	case "RL.3", "RL3", "3":
		label, code = "RL.3", 3
	default:
		return "", 0, "", &ValidationError{Message: fmt.Sprintf("invalid gas tariff %q: expected RL.1, RL.2, or RL.3", raw)}
	}
	if label != expectedLabel {
		return "", 0, "", &ValidationError{Message: fmt.Sprintf("gas tariff %s is incompatible with annual consumption %d kWh/year (expected %s; supported bands: RL.1 <=5000, RL.2 5001-15000, RL.3 15001-50000)", label, consumptionKWh, expectedLabel)}
	}
	return label, code, gasTariffModeExplicit, nil
}

// NormalizeOfferType canonicalizes an offer type filter ("electricity", "gas", "combined", or "").
func NormalizeOfferType(raw string) (string, error) {
	if HasInvalidInputText(raw) {
		return "", &ValidationError{Message: "invalid offer type: must be valid UTF-8 without control characters"}
	}
	t := strings.ToLower(strings.TrimSpace(raw))
	if t == "" {
		return "", nil
	}
	switch t {
	case "electricity", "electricidad", "luz", "e":
		return "electricity", nil
	case "gas", "g":
		return "gas", nil
	case "combined", "combinada", "dual", "c":
		return "combined", nil
	default:
		return "", &ValidationError{Message: fmt.Sprintf("invalid offer type %q: expected electricity, gas, or combined", raw)}
	}
}

func normalizeUpstreamOfferType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "electricidad":
		return "electricity"
	case "gas":
		return "gas"
	case "combinada":
		return "combined"
	default:
		return strings.TrimSpace(raw)
	}
}

func validateOptionalTextFilter(raw, fieldName string) error {
	if raw == "" {
		return nil
	}
	if HasInvalidInputText(raw) {
		return &ValidationError{Message: fmt.Sprintf("invalid %s: must be valid UTF-8 without control characters", fieldName)}
	}
	if utf8.RuneCountInString(raw) > MaxQueryLength {
		return &ValidationError{Message: fmt.Sprintf("invalid %s: must be <= %d characters", fieldName, MaxQueryLength)}
	}
	if strings.TrimSpace(raw) == "" {
		return &ValidationError{Message: fmt.Sprintf("invalid %s: must not be blank", fieldName)}
	}
	if foldText(raw) == "" {
		return &ValidationError{Message: fmt.Sprintf("invalid %s: must contain at least one letter or digit", fieldName)}
	}
	return nil
}

// ValidatePowerRat validates an exact rational power value against [0.1, 15.0] kW for 2.0TD
// before float64 rounding could push an out-of-range input back into range.
func ValidatePowerRat(rat *big.Rat, v float64, name string) error {
	if rat == nil || math.IsNaN(v) || math.IsInf(v, 0) || rat.Cmp(minPowerRat) < 0 || rat.Cmp(maxPowerRat) > 0 {
		return &ValidationError{Message: fmt.Sprintf("invalid %s: must be between %.1f and %.1f kW for 2.0TD", name, MinPowerKW, MaxPower20TDKW)}
	}
	return nil
}

// ParseStrictPowerKW parses a strict decimal string and checks exact rational bounds [0.1, 15.0] kW.
func ParseStrictPowerKW(raw, name string) (float64, error) {
	if HasInvalidInputText(raw) {
		return 0, &ValidationError{Message: fmt.Sprintf("invalid %s: contains invalid UTF-8 or control characters", name)}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, &ValidationError{Message: fmt.Sprintf("%s must not be empty", name)}
	}
	rat, v, err := ParseBoundedJSONDecimal([]byte(trimmed))
	if err != nil {
		return 0, &ValidationError{Message: fmt.Sprintf("invalid %s %q: expected decimal number", name, raw)}
	}
	if err := ValidatePowerRat(rat, v, name); err != nil {
		return 0, err
	}
	return v, nil
}

func validatePowerKW(v float64, name string) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < MinPowerKW || v > MaxPower20TDKW {
		return &ValidationError{Message: fmt.Sprintf("invalid %s %v: must be between %.1f and %.1f kW for 2.0TD", name, v, MinPowerKW, MaxPower20TDKW)}
	}
	return nil
}

// ResolveElectricityOptions validates and resolves all electricity comparison options before I/O.
func ResolveElectricityOptions(opts ElectricityOptions) (ElectricityQueryEcho, error) {
	cp, err := ValidatePostalCode(opts.PostalCode)
	if err != nil {
		return ElectricityQueryEcho{}, err
	}
	tariffLabel, tariffCode, err := NormalizeElectricityTariff(opts.Tariff)
	if err != nil {
		return ElectricityQueryEcho{}, err
	}

	basePower := opts.PowerKW
	if !opts.PowerSet && basePower == 0 {
		basePower = DefaultElectricityPowerKW
	}
	if err := validatePowerKW(basePower, "power"); err != nil {
		return ElectricityQueryEcho{}, err
	}
	p1KW := basePower
	p2KW := basePower
	if opts.PowerP1KW != nil {
		if err := validatePowerKW(*opts.PowerP1KW, "power-p1"); err != nil {
			return ElectricityQueryEcho{}, err
		}
		p1KW = *opts.PowerP1KW
	}
	if opts.PowerP2KW != nil {
		if err := validatePowerKW(*opts.PowerP2KW, "power-p2"); err != nil {
			return ElectricityQueryEcho{}, err
		}
		p2KW = *opts.PowerP2KW
	}

	hasAnySplit := opts.ConsumptionP1KWh != nil || opts.ConsumptionP2KWh != nil || opts.ConsumptionP3KWh != nil
	hasAllSplit := opts.ConsumptionP1KWh != nil && opts.ConsumptionP2KWh != nil && opts.ConsumptionP3KWh != nil
	if hasAnySplit && !hasAllSplit {
		return ElectricityQueryEcho{}, &ValidationError{Message: "consumption period overrides require all three periods: consumption-p1, consumption-p2, and consumption-p3"}
	}

	var annual, cP1, cP2, cP3 int
	var splitMode string
	if hasAllSplit {
		cP1 = *opts.ConsumptionP1KWh
		cP2 = *opts.ConsumptionP2KWh
		cP3 = *opts.ConsumptionP3KWh
		if cP1 < 0 || cP2 < 0 || cP3 < 0 ||
			cP1 > MaxElectricityConsumptionKWh ||
			cP2 > MaxElectricityConsumptionKWh ||
			cP3 > MaxElectricityConsumptionKWh {
			return ElectricityQueryEcho{}, &ValidationError{Message: fmt.Sprintf("each consumption period (p1, p2, p3) must be between 0 and %d kWh/year", MaxElectricityConsumptionKWh)}
		}
		sum := cP1 + cP2 + cP3
		if sum < MinConsumptionKWh || sum > MaxElectricityConsumptionKWh {
			return ElectricityQueryEcho{}, &ValidationError{Message: fmt.Sprintf("total consumption (p1+p2+p3=%d) must be between %d and %d kWh/year", sum, MinConsumptionKWh, MaxElectricityConsumptionKWh)}
		}
		if opts.ConsumptionSet && opts.ConsumptionKWh != sum {
			return ElectricityQueryEcho{}, &ValidationError{Message: fmt.Sprintf("consumption (%d) must equal consumption-p1 + consumption-p2 + consumption-p3 (%d)", opts.ConsumptionKWh, sum)}
		}
		annual = sum
		splitMode = elecSplitModeExplicit
	} else {
		annual = opts.ConsumptionKWh
		if !opts.ConsumptionSet && annual == 0 {
			annual = DefaultElectricityConsumption
		}
		if annual < MinConsumptionKWh || annual > MaxElectricityConsumptionKWh {
			return ElectricityQueryEcho{}, &ValidationError{Message: fmt.Sprintf("invalid consumption %d: must be between %d and %d kWh/year", annual, MinConsumptionKWh, MaxElectricityConsumptionKWh)}
		}
		// Match CNMC's observed 2.0TD web comparator default split using exact integer arithmetic:
		// P2 = floor(24.6%), P3 = floor(46.8%), P1 = remainder (~28.6%). For 2600 kWh -> 745/639/1216.
		cP2 = (annual * 246) / 1000
		cP3 = (annual * 468) / 1000
		cP1 = annual - cP2 - cP3
		splitMode = elecSplitModeEstimated
	}

	if opts.Limit < 0 || opts.Limit > MaxComparatorLimit {
		return ElectricityQueryEcho{}, &ValidationError{Message: fmt.Sprintf("invalid limit %d: must be between 0 and %d", opts.Limit, MaxComparatorLimit)}
	}
	if opts.Offset < 0 || opts.Offset > MaxComparatorOffset {
		return ElectricityQueryEcho{}, &ValidationError{Message: fmt.Sprintf("invalid offset %d: must be between 0 and %d", opts.Offset, MaxComparatorOffset)}
	}

	maxPower := math.Max(p1KW, p2KW)

	return ElectricityQueryEcho{
		PostalCode:           cp,
		Tariff:               tariffLabel,
		TariffCode:           tariffCode,
		PowerMaxKW:           maxPower,
		PowerP1KW:            p1KW,
		PowerP2KW:            p2KW,
		ConsumptionAnnualKWh: annual,
		ConsumptionP1KWh:     cP1,
		ConsumptionP2KWh:     cP2,
		ConsumptionP3KWh:     cP3,
		ConsumptionSplitMode: splitMode,
		Home:                 opts.Home,
		IncludeServices:      opts.IncludeServices,
		IncludePermanence:    opts.IncludePermanence,
		GreenOnly:            opts.GreenOnly,
	}, nil
}

// ResolveGasOptions validates and resolves all gas comparison options before I/O.
func ResolveGasOptions(opts GasOptions) (GasQueryEcho, error) {
	cp, err := ValidatePostalCode(opts.PostalCode)
	if err != nil {
		return GasQueryEcho{}, err
	}
	consumption := opts.ConsumptionKWh
	tariffLabel, tariffCode, mode, err := NormalizeGasTariff(opts.Tariff, consumption)
	if err != nil {
		return GasQueryEcho{}, err
	}
	if opts.Limit < 0 || opts.Limit > MaxComparatorLimit {
		return GasQueryEcho{}, &ValidationError{Message: fmt.Sprintf("invalid limit %d: must be between 0 and %d", opts.Limit, MaxComparatorLimit)}
	}
	if opts.Offset < 0 || opts.Offset > MaxComparatorOffset {
		return GasQueryEcho{}, &ValidationError{Message: fmt.Sprintf("invalid offset %d: must be between 0 and %d", opts.Offset, MaxComparatorOffset)}
	}
	return GasQueryEcho{
		PostalCode:           cp,
		Tariff:               tariffLabel,
		TariffCode:           tariffCode,
		TariffSelectionMode:  mode,
		ConsumptionAnnualKWh: consumption,
		Home:                 opts.Home,
		IncludeServices:      opts.IncludeServices,
		IncludePermanence:    opts.IncludePermanence,
	}, nil
}

// ValidateOffersOptions validates options for `/APIPublica/ofertas` before I/O.
func ValidateOffersOptions(opts OffersOptions, now time.Time) (isoDate, cnmcDate, normType string, err error) {
	isoDate, cnmcDate, err = NormalizeDate(opts.Date, now)
	if err != nil {
		return "", "", "", err
	}
	normType, err = NormalizeOfferType(opts.Type)
	if err != nil {
		return "", "", "", err
	}
	if err := validateOptionalTextFilter(opts.Query, "query"); err != nil {
		return "", "", "", err
	}
	if opts.Limit < 0 || opts.Limit > MaxCatalogLimit {
		return "", "", "", &ValidationError{Message: fmt.Sprintf("invalid limit %d: must be between 0 and %d", opts.Limit, MaxCatalogLimit)}
	}
	if opts.Offset < 0 || opts.Offset > MaxCatalogOffset {
		return "", "", "", &ValidationError{Message: fmt.Sprintf("invalid offset %d: must be between 0 and %d", opts.Offset, MaxCatalogOffset)}
	}
	return isoDate, cnmcDate, normType, nil
}

// ValidateParamsOptions validates options for `/APIPublica/parametros` before I/O.
func ValidateParamsOptions(opts ParamsOptions, now time.Time) (isoDate, cnmcDate string, err error) {
	isoDate, cnmcDate, err = NormalizeDate(opts.Date, now)
	if err != nil {
		return "", "", err
	}
	if err := validateOptionalTextFilter(opts.Group, "group"); err != nil {
		return "", "", err
	}
	if err := validateOptionalTextFilter(opts.Query, "query"); err != nil {
		return "", "", err
	}
	if opts.Limit < 0 || opts.Limit > MaxCatalogLimit {
		return "", "", &ValidationError{Message: fmt.Sprintf("invalid limit %d: must be between 0 and %d", opts.Limit, MaxCatalogLimit)}
	}
	if opts.Offset < 0 || opts.Offset > MaxCatalogOffset {
		return "", "", &ValidationError{Message: fmt.Sprintf("invalid offset %d: must be between 0 and %d", opts.Offset, MaxCatalogOffset)}
	}
	return isoDate, cnmcDate, nil
}

// ValidateProvincesQuery validates an optional province filter before I/O.
func ValidateProvincesQuery(query string) error {
	return validateOptionalTextFilter(query, "query")
}

// ParseSpanishFloat parses Spanish comma-decimal or dot-decimal numeric strings
// (e.g. "41,156426 ", "0,119911", "1.234,56", "-0,5", "0") into *float64.
// Non-numeric text values (e.g. "Comercializadora COR", "S") or empty strings return (nil, false)
// and NEVER fabricate 0.
func ParseSpanishFloat(raw string) (*float64, bool) {
	if !utf8.ValidString(raw) {
		return nil, false
	}
	s := strings.TrimFunc(raw, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == '\u00a0' || r == '\u202f'
	})
	if s == "" || len(s) > 64 {
		return nil, false
	}
	sign := ""
	if s[0] == '-' || s[0] == '+' {
		if s[0] == '-' {
			sign = "-"
		}
		s = s[1:]
		if s == "" {
			return nil, false
		}
	}
	body, ok := canonicalizeSpanishNumberBody(s)
	if !ok {
		return nil, false
	}
	canonical := sign + body
	rat, ok := new(big.Rat).SetString(canonical)
	if !ok {
		return nil, false
	}
	v, err := strconv.ParseFloat(canonical, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, false
	}
	if rat.Sign() != 0 && v == 0 {
		return nil, false
	}
	if v == 0 {
		v = 0
	}
	return &v, true
}

func isGroupingSpace(r rune) bool {
	return r == ' ' || r == '\u00a0' || r == '\u202f'
}

func validateThousandsGroups(groups []string) (string, bool) {
	if len(groups) < 2 {
		return "", false
	}
	if len(groups[0]) < 1 || len(groups[0]) > 3 || !isAllASCIIDigits(groups[0]) {
		return "", false
	}
	var b strings.Builder
	b.WriteString(groups[0])
	for _, g := range groups[1:] {
		if len(g) != 3 || !isAllASCIIDigits(g) {
			return "", false
		}
		b.WriteString(g)
	}
	return b.String(), true
}

func parseSpanishIntPart(s string, allowDotThousands bool) (string, bool) {
	if s == "" {
		return "", false
	}
	hasDot := strings.ContainsRune(s, '.')
	hasSpace := strings.IndexFunc(s, isGroupingSpace) >= 0
	if hasDot && hasSpace {
		return "", false
	}
	if !hasDot && !hasSpace {
		if !isAllASCIIDigits(s) {
			return "", false
		}
		return s, true
	}
	if hasDot {
		if !allowDotThousands {
			return "", false
		}
		return validateThousandsGroups(strings.Split(s, "."))
	}
	var groups []string
	start := 0
	for i, r := range s {
		if isGroupingSpace(r) {
			groups = append(groups, s[start:i])
			start = i + utf8.RuneLen(r)
		}
	}
	groups = append(groups, s[start:])
	return validateThousandsGroups(groups)
}

func canonicalizeSpanishNumberBody(body string) (string, bool) {
	commaCount := strings.Count(body, ",")
	if commaCount > 1 {
		return "", false
	}
	if commaCount == 1 {
		idx := strings.IndexByte(body, ',')
		intPart := body[:idx]
		fracPart := body[idx+1:]
		if !isAllASCIIDigits(fracPart) {
			return "", false
		}
		cleanInt, ok := parseSpanishIntPart(intPart, true)
		if !ok {
			return "", false
		}
		return cleanInt + "." + fracPart, true
	}
	dotCount := strings.Count(body, ".")
	if dotCount == 0 {
		return parseSpanishIntPart(body, false)
	}
	if dotCount == 1 {
		idx := strings.IndexByte(body, '.')
		intPart := body[:idx]
		fracPart := body[idx+1:]
		if !isAllASCIIDigits(fracPart) {
			return "", false
		}
		cleanInt, ok := parseSpanishIntPart(intPart, false)
		if !ok {
			return "", false
		}
		return cleanInt + "." + fracPart, true
	}
	return parseSpanishIntPart(body, true)
}

// foldText normalizes strings for accent-insensitive Spanish matching (NFC and NFD safe).
func foldText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		switch r {
		case 'á', 'à', 'ä', 'â':
			b.WriteByte('a')
		case 'é', 'è', 'ë', 'ê':
			b.WriteByte('e')
		case 'í', 'ì', 'ï', 'î':
			b.WriteByte('i')
		case 'ó', 'ò', 'ö', 'ô':
			b.WriteByte('o')
		case 'ú', 'ù', 'ü', 'û':
			b.WriteByte('u')
		case 'ñ':
			b.WriteByte('n')
		case 'ç':
			b.WriteByte('c')
		default:
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' {
				b.WriteRune(r)
			} else {
				b.WriteByte(' ')
			}
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func normalizeValueToken(s string) string {
	t := strings.ToLower(strings.TrimSpace(s))
	// Canonicalize Spanish comma decimals to dot decimals when flanked by digits.
	var b strings.Builder
	b.Grow(len(t))
	for i := 0; i < len(t); i++ {
		if t[i] == ',' && i > 0 && i+1 < len(t) && t[i-1] >= '0' && t[i-1] <= '9' && t[i+1] >= '0' && t[i+1] <= '9' {
			b.WriteByte('.')
			continue
		}
		b.WriteByte(t[i])
	}
	return b.String()
}

func hasSignificantSignOrDecimal(raw string) bool {
	t := strings.TrimSpace(raw)
	if t == "" {
		return false
	}
	if t[0] == '-' || t[0] == '+' {
		return true
	}
	for i := 1; i+1 < len(t); i++ {
		if (t[i] == ',' || t[i] == '.') && t[i-1] >= '0' && t[i-1] <= '9' && t[i+1] >= '0' && t[i+1] <= '9' {
			return true
		}
	}
	return false
}

func matchesParamQuery(p RegulatoryParam, rawQuery string) bool {
	trimmedQ := strings.TrimSpace(rawQuery)
	if trimmedQ == "" {
		return true
	}
	valStr := ""
	if p.ValueRaw != nil {
		valStr = *p.ValueRaw
	}
	if hasSignificantSignOrDecimal(trimmedQ) {
		if qNum, ok := ParseSpanishFloat(trimmedQ); ok {
			if p.ValueNumeric != nil && *p.ValueNumeric == *qNum {
				return true
			}
			// Also allow exact sign-preserving substring match on raw value / name / group
			// without erasing '-' or decimal separators.
			normQ := normalizeValueToken(trimmedQ)
			normVal := normalizeValueToken(valStr)
			if normQ != "" && strings.Contains(normVal, normQ) {
				// Prevent unsigned "0.5" from matching "-0.5" when preceded by '-'.
				if normQ[0] != '-' && normQ[0] != '+' {
					idx := strings.Index(normVal, normQ)
					if idx == 0 || normVal[idx-1] != '-' {
						return true
					}
				} else {
					return true
				}
			}
			return strings.Contains(strings.ToLower(p.Name), strings.ToLower(trimmedQ)) ||
				strings.Contains(strings.ToLower(p.Group), strings.ToLower(trimmedQ))
		}
		// Non-numeric query containing sign/decimal (e.g. "2.0TD" or "PEAJES-1"):
		// match sign/decimal-preserving substring first, plus folded match if no leading sign.
		normQ := normalizeValueToken(trimmedQ)
		if strings.Contains(normalizeValueToken(p.Name+" "+p.Group+" "+valStr), normQ) {
			return true
		}
		if trimmedQ[0] == '-' || trimmedQ[0] == '+' {
			return false
		}
	}
	queryFold := foldText(trimmedQ)
	if queryFold == "" {
		return false
	}
	haystack := foldText(p.Name + " " + p.Group + " " + valStr)
	return strings.Contains(haystack, queryFold)
}

func sortComparatorOffers(offers []ComparatorOffer) {
	sort.SliceStable(offers, func(i, j int) bool {
		a, b := offers[i], offers[j]
		aHas, bHas := a.FirstYearEUR != nil, b.FirstYearEUR != nil
		if aHas != bHas {
			return aHas
		}
		if aHas && bHas && *a.FirstYearEUR != *b.FirstYearEUR {
			return *a.FirstYearEUR < *b.FirstYearEUR
		}
		aID, bID := 0, 0
		if a.ID != nil {
			aID = *a.ID
		}
		if b.ID != nil {
			bID = *b.ID
		}
		if aID != bID {
			return aID < bID
		}
		return foldText(a.OfferName) < foldText(b.OfferName)
	})
}

func paginateSlice[T any](items []T, offset, limit int) []T {
	if offset > len(items) {
		offset = len(items)
	}
	page := items[offset:]
	if limit > 0 && len(page) > limit {
		page = page[:limit]
	}
	if page == nil {
		return []T{}
	}
	return page
}
