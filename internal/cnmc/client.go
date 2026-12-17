package cnmc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultBaseURL is the official CNMC Energy Offers Comparator API base URL.
	DefaultBaseURL = "https://comparador.cnmc.gob.es/api"

	pathPublicOffers     = "/APIPublica/ofertas"
	pathPublicParams     = "/APIPublica/parametros"
	pathCompareElec      = "/publico/ofertas/electricidad"
	pathCompareGas       = "/publico/ofertas/gas"
	pathProvinces        = "/publico/provincias"
	pathProfiles         = "/publico/listadoPerfiles"
	pathPVPCLatestDate   = "/publico/preciosPVPC/ultimaFecha"
	defaultHTTPTimeout   = 25 * time.Second
	defaultRetryDelay    = 400 * time.Millisecond
	maxRetryAfterSecs    = 5
	maxRetryAfterDelay   = time.Duration(maxRetryAfterSecs) * time.Second
	maxRetryAfterHintLen = 64
	maxRedirects         = 4
	maxResponseBytes     = 16 << 20 // 16 MiB decompressed cap
	userAgent            = "comparador-energia-cli/0.1 (+https://github.com/AbrahamCete/comparador-energia-cli)"
)

type nonRetryableError struct {
	err error
}

func (e *nonRetryableError) Error() string { return e.err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.err }

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithBaseURL overrides the upstream API base URL (loopback-only when coming from env).
func WithBaseURL(raw string) ClientOption {
	return func(c *Client) {
		trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
		if canon, err := ValidateLoopbackBaseURL(trimmed); err == nil {
			c.baseURL = canon
			return
		}
		c.baseURL = trimmed
	}
}

// WithHTTPClient injects a custom *http.Client (tests/custom transport).
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithRetryDelay overrides the transient retry backoff (0 disables sleep in tests).
func WithRetryDelay(d time.Duration) ClientOption {
	return func(c *Client) {
		if d >= 0 {
			c.retryDelay = d
		}
	}
}

// WithNowFunc overrides the current clock for deterministic tests.
func WithNowFunc(fn func() time.Time) ClientOption {
	return func(c *Client) {
		if fn != nil {
			c.nowFunc = fn
		}
	}
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// ValidateLoopbackBaseURL strictly validates COMPARADOR_ENERGIA_BASE_URL for local testing only.
// Rejects non-loopback hosts, Unicode lookalikes, unbracketed IPv6 authorities,
// userinfo, queries, ForceQuery, fragments, empty ports, and invalid UTF-8/controls.
// Canonicalizes scheme and loopback host to lowercase ASCII so proxy/origin checks are uniform.
func ValidateLoopbackBaseURL(raw string) (string, error) {
	if HasInvalidInputText(raw) {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL must be valid UTF-8 without control characters"}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL must not be empty"}
	}
	if strings.Contains(trimmed, "#") {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL must not contain a fragment"}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL is not a valid URL"}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL must use http or https"}
	}
	if u.User != nil {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL must not include credentials"}
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL must not include query parameters"}
	}
	if u.Fragment != "" {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL must not include a fragment"}
	}
	if u.Host == "" {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL must include a loopback host"}
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL must not contain an empty port"}
	}
	if strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL IPv6 addresses must be enclosed in brackets"}
	}
	host := u.Hostname()
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL has an invalid port"}
		}
	}
	if !isLoopbackHost(host) {
		return "", &ValidationError{Message: "COMPARADOR_ENERGIA_BASE_URL is restricted to loopback hosts (localhost, 127.0.0.1, ::1)"}
	}

	canonHost := canonicalLoopbackHost(host)
	u.Scheme = scheme
	if port != "" {
		u.Host = net.JoinHostPort(canonHost, port)
	} else if strings.Contains(canonHost, ":") {
		u.Host = "[" + canonHost + "]"
	} else {
		u.Host = canonHost
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func canonicalLoopbackHost(host string) string {
	if equalFoldASCII(host, "localhost") {
		return "localhost"
	}
	if ip := net.ParseIP(host); ip != nil {
		return strings.ToLower(ip.String())
	}
	return strings.ToLower(host)
}

func isLoopbackHost(host string) bool {
	if equalFoldASCII(host, "localhost") {
		return true
	}
	if strings.Contains(host, "%") {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

// Client is a hardened read-only HTTP GET client for Spain's CNMC Energy Offers Comparator.
type Client struct {
	baseURL    string
	httpClient *http.Client
	retryDelay time.Duration
	nowFunc    func() time.Time
}

// NewClient constructs a hardened read-only CNMC client.
func NewClient(opts ...ClientOption) *Client {
	c := &Client{
		baseURL:    DefaultBaseURL,
		retryDelay: defaultRetryDelay,
		nowFunc:    time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if c.httpClient == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if isLoopbackBaseURL(c.baseURL) {
			// Local loopback test overrides must never route through HTTP_PROXY/HTTPS_PROXY
			// and must only ever dial verified loopback addresses across all hops.
			tr.Proxy = nil
			tr.DialContext = makeLoopbackDialContext(tr.DialContext)
		}
		c.httpClient = &http.Client{
			Transport:     tr,
			CheckRedirect: makeRedirectChecker(c.baseURL),
		}
	} else {
		cloned := *c.httpClient
		cloned.CheckRedirect = makeRedirectChecker(c.baseURL)
		c.httpClient = &cloned
	}
	return c
}

// Now returns the client's configured clock (used for default Europe/Madrid date queries).
func (c *Client) Now() time.Time {
	if c == nil || c.nowFunc == nil {
		return time.Now()
	}
	return c.nowFunc()
}

func makeLoopbackDialContext(baseDial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if baseDial == nil {
		d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		baseDial = d.DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || !isLoopbackHost(host) {
			return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback transport refused non-loopback dial target"}}
		}
		if ip := net.ParseIP(host); ip != nil {
			if !ip.IsLoopback() {
				return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback transport refused non-loopback IP"}}
			}
			return baseDial(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, "localhost")
		if err != nil {
			return nil, err
		}
		var lastErr error
		dialed := false
		for _, ipAddr := range ips {
			if !ipAddr.IP.IsLoopback() {
				continue
			}
			dialed = true
			conn, derr := baseDial(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		if !dialed {
			return nil, &nonRetryableError{err: &UpstreamError{Message: "localhost did not resolve to a loopback IP"}}
		}
		return nil, lastErr
	}
}

func canonicalPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if equalFoldASCII(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// makeRedirectChecker enforces strict 3-tuple RFC 6454 origin parity (scheme, host, port)
// and never leaks raw upstream URLs in error messages.
func makeRedirectChecker(baseRaw string) func(req *http.Request, via []*http.Request) error {
	baseU, _ := url.Parse(baseRaw)
	loopbackBase := baseU != nil && isLoopbackHost(baseU.Hostname())
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream exceeded redirect limit"}}
		}
		orig := baseU
		if orig == nil && len(via) > 0 {
			orig = via[0].URL
		}
		if orig == nil || req.URL == nil {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect target could not be verified"}}
		}
		if !equalFoldASCII(orig.Scheme, req.URL.Scheme) {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream attempted cross-scheme redirect (blocked)"}}
		}
		if !equalFoldASCII(orig.Hostname(), req.URL.Hostname()) || canonicalPort(orig) != canonicalPort(req.URL) {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream attempted cross-origin redirect (blocked)"}}
		}
		if req.URL.User != nil {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect contained credentials (blocked)"}}
		}
		req.URL.Scheme = strings.ToLower(req.URL.Scheme)
		if loopbackBase {
			canonHost := canonicalLoopbackHost(req.URL.Hostname())
			if p := req.URL.Port(); p != "" {
				req.URL.Host = net.JoinHostPort(canonHost, p)
			} else if strings.Contains(canonHost, ":") {
				req.URL.Host = "[" + canonHost + "]"
			} else {
				req.URL.Host = canonHost
			}
		}
		return nil
	}
}

// CompareElectricity compares electricity tariffs for a Spanish postal code, power, and annual consumption.
func (c *Client) CompareElectricity(ctx context.Context, opts ElectricityOptions) (*ElectricityComparisonResult, error) {
	echo, err := ResolveElectricityOptions(opts)
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("tipoSuministro", "E")
	q.Set("codigoPostal", echo.PostalCode)
	q.Set("vivienda", strconv.FormatBool(echo.Home))
	if echo.IncludeServices {
		q.Set("serviciosAdicionales", "2")
	} else {
		q.Set("serviciosAdicionales", "1")
	}
	if echo.IncludePermanence {
		q.Set("permanencia", "2")
	} else {
		q.Set("permanencia", "1")
	}
	q.Set("tarifa", strconv.Itoa(echo.TariffCode))

	pMaxStr := strconv.FormatFloat(echo.PowerMaxKW, 'f', -1, 64)
	p1Str := strconv.FormatFloat(echo.PowerP1KW, 'f', -1, 64)
	p2Str := strconv.FormatFloat(echo.PowerP2KW, 'f', -1, 64)
	q.Set("potencia", pMaxStr)
	q.Set("potenciaPrimeraFranja", p1Str)
	q.Set("potenciaSegundaFranja", p2Str)
	q.Set("potenciaTerceraFranja", p2Str)
	q.Set("potenciaCuartaFranja", p2Str)
	q.Set("potenciaQuintaFranja", p2Str)
	q.Set("potenciaSextaFranja", p2Str)

	q.Set("consumoAnualE", strconv.Itoa(echo.ConsumptionAnnualKWh))
	q.Set("consumoPrimeraFranja", strconv.Itoa(echo.ConsumptionP1KWh))
	q.Set("consumoSegundaFranja", strconv.Itoa(echo.ConsumptionP2KWh))
	q.Set("consumoTerceraFranja", strconv.Itoa(echo.ConsumptionP3KWh))
	q.Set("consumoCuartaFranja", "0")
	q.Set("consumoQuintaFranja", "0")
	q.Set("consumoSextaFranja", "0")

	body, err := c.getJSON(ctx, pathCompareElec, q, "electricity")
	if err != nil {
		return nil, err
	}
	decoded, err := decodeComparatorEnvelope(ctx, body, "electricity")
	if err != nil {
		return nil, err
	}

	warnings := append([]string(nil), decoded.Warnings...)
	if eff := decoded.EffectiveConsumption; eff != nil {
		if consumptionDiffers(eff, echo.ConsumptionP1KWh, echo.ConsumptionP2KWh, echo.ConsumptionP3KWh) {
			warnings = append(warnings, fmt.Sprintf(
				"upstream returned effective consumption (P1=%s, P2=%s, P3=%s kWh) differing from requested (P1=%d, P2=%d, P3=%d kWh)",
				formatOptFloat(eff.P1KWh), formatOptFloat(eff.P2KWh), formatOptFloat(eff.P3KWh),
				echo.ConsumptionP1KWh, echo.ConsumptionP2KWh, echo.ConsumptionP3KWh,
			))
		}
	}

	var filtered []ComparatorOffer
	var historicalRefs []ComparatorOffer
	contradictServices := 0
	contradictPermanence := 0
	for _, o := range decoded.Offers {
		if !echo.IncludeServices && o.AdditionalServices != nil && *o.AdditionalServices {
			contradictServices++
		}
		if !echo.IncludePermanence && o.HasPenalty != nil && *o.HasPenalty {
			contradictPermanence++
		}
		if opts.GreenOnly && (o.GreenEnergy == nil || !*o.GreenEnergy) {
			continue
		}
		if isHistoricalElectricityReference(o) {
			o.PriceBasis = PriceBasisHistoricalTrailing12M
			historicalRefs = append(historicalRefs, o)
			continue
		}
		if isProspectiveRegulatedElectricity(o) {
			o.PriceBasis = PriceBasisProspectiveRegulated
		} else {
			o.PriceBasis = PriceBasisProspectiveCommercial
		}
		filtered = append(filtered, o)
	}
	if contradictServices > 0 {
		warnings = append(warnings, fmt.Sprintf("upstream returned %d offer(s) requiring additional services despite include_services=false", contradictServices))
	}
	if contradictPermanence > 0 {
		warnings = append(warnings, fmt.Sprintf("upstream returned %d offer(s) with permanence/penalty despite include_permanence=false", contradictPermanence))
	}

	sortComparatorOffers(filtered)
	sortComparatorOffers(historicalRefs)
	page := paginateSlice(filtered, opts.Offset, opts.Limit)

	var notes []string
	if echo.ConsumptionSplitMode == elecSplitModeEstimated {
		notes = append(notes, fmt.Sprintf("Consumption split across 2.0TD periods (P1=%d, P2=%d, P3=%d kWh) used CNMC's observed 2.0TD default ratios (P2=floor(24.6%%), P3=floor(46.8%%), P1=remainder).", echo.ConsumptionP1KWh, echo.ConsumptionP2KWh, echo.ConsumptionP3KWh))
	}
	hasHistoricalZeroYear2 := false
	hasSurfacedRegulated := false
	for _, h := range historicalRefs {
		hasSurfacedRegulated = true
		if h.SecondYearEUR != nil && *h.SecondYearEUR == 0 {
			hasHistoricalZeroYear2 = true
		}
	}
	for _, o := range page {
		if o.PriceBasis == PriceBasisProspectiveRegulated {
			hasSurfacedRegulated = true
			break
		}
	}
	if hasHistoricalZeroYear2 {
		notes = append(notes, PVPCSecondYearNote)
	}
	if hasSurfacedRegulated {
		notes = append(notes, PVPCRegulatedEligibilityNote)
	}

	return &ElectricityComparisonResult{
		Query:                echo,
		EffectiveConsumption: decoded.EffectiveConsumption,
		UpstreamTotal:        decoded.RawTotal,
		DiscardedRows:        decoded.Discarded,
		TotalMatching:        len(filtered),
		Offset:               opts.Offset,
		Limit:                opts.Limit,
		Count:                len(page),
		Offers:               page,
		HistoricalReferences: historicalRefs,
		UpstreamWarnings:     decoded.UpstreamWarnings,
		Warnings:             warnings,
		Notes:                notes,
		Source:               makeSource("Electricity Tariff Comparison", "/api"+pathCompareElec, EndpointTypePublicWeb, isLoopbackBaseURL(c.baseURL)),
	}, nil
}

func isHistoricalElectricityReference(o ComparatorOffer) bool {
	if strings.EqualFold(o.ElectricityType, "PVPC") {
		return true
	}
	return o.ID != nil && *o.ID == 180
}

func isProspectiveRegulatedElectricity(o ComparatorOffer) bool {
	if strings.EqualFold(o.ElectricityType, "COR") {
		return true
	}
	return o.ID != nil && *o.ID == 100
}

func consumptionDiffers(eff *EffectiveConsumptionEcho, reqP1, reqP2, reqP3 int) bool {
	if eff == nil {
		return false
	}
	if eff.P1KWh != nil && math.Abs(*eff.P1KWh-float64(reqP1)) > 0.5 {
		return true
	}
	if eff.P2KWh != nil && math.Abs(*eff.P2KWh-float64(reqP2)) > 0.5 {
		return true
	}
	if eff.P3KWh != nil && math.Abs(*eff.P3KWh-float64(reqP3)) > 0.5 {
		return true
	}
	return false
}

func formatOptFloat(v *float64) string {
	if v == nil {
		return "N/D"
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}

// CompareGas compares natural gas tariffs (including regulated TUR) for a Spanish postal code and consumption.
func (c *Client) CompareGas(ctx context.Context, opts GasOptions) (*GasComparisonResult, error) {
	echo, err := ResolveGasOptions(opts)
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("tipoSuministro", "G")
	q.Set("codigoPostal", echo.PostalCode)
	q.Set("vivienda", strconv.FormatBool(echo.Home))
	if echo.IncludeServices {
		q.Set("serviciosAdicionales", "2")
	} else {
		q.Set("serviciosAdicionales", "1")
	}
	if echo.IncludePermanence {
		q.Set("permanencia", "2")
	} else {
		q.Set("permanencia", "1")
	}
	q.Set("tarifa", strconv.Itoa(echo.TariffCode))
	consStr := strconv.Itoa(echo.ConsumptionAnnualKWh)
	q.Set("consumoAnualG", consStr)
	q.Set("consumo", consStr)

	body, err := c.getJSON(ctx, pathCompareGas, q, "gas")
	if err != nil {
		return nil, err
	}
	decoded, err := decodeComparatorEnvelope(ctx, body, "gas")
	if err != nil {
		return nil, err
	}

	warnings := append([]string(nil), decoded.Warnings...)
	offers := make([]ComparatorOffer, 0, len(decoded.Offers))
	contradictServices := 0
	contradictPermanence := 0
	for _, o := range decoded.Offers {
		if !echo.IncludeServices && o.AdditionalServices != nil && *o.AdditionalServices {
			contradictServices++
		}
		if !echo.IncludePermanence && o.HasPenalty != nil && *o.HasPenalty {
			contradictPermanence++
		}
		if strings.EqualFold(o.GasType, "CTUR") {
			o.PriceBasis = PriceBasisProspectiveRegulated
		} else {
			o.PriceBasis = PriceBasisProspectiveCommercial
		}
		offers = append(offers, o)
	}
	if contradictServices > 0 {
		warnings = append(warnings, fmt.Sprintf("upstream returned %d offer(s) requiring additional services despite include_services=false", contradictServices))
	}
	if contradictPermanence > 0 {
		warnings = append(warnings, fmt.Sprintf("upstream returned %d offer(s) with permanence/penalty despite include_permanence=false", contradictPermanence))
	}

	sortComparatorOffers(offers)
	page := paginateSlice(offers, opts.Offset, opts.Limit)

	var notes []string
	if echo.TariffSelectionMode == gasTariffModeAuto {
		notes = append(notes, fmt.Sprintf("Gas access tariff %s (code %d) was selected automatically from %d kWh/year consumption.", echo.Tariff, echo.TariffCode, echo.ConsumptionAnnualKWh))
	}

	return &GasComparisonResult{
		Query:            echo,
		UpstreamTotal:    decoded.RawTotal,
		DiscardedRows:    decoded.Discarded,
		TotalMatching:    len(offers),
		Offset:           opts.Offset,
		Limit:            opts.Limit,
		Count:            len(page),
		Offers:           page,
		UpstreamWarnings: decoded.UpstreamWarnings,
		Warnings:         warnings,
		Notes:            notes,
		Source:           makeSource("Gas Tariff Comparison", "/api"+pathCompareGas, EndpointTypePublicWeb, isLoopbackBaseURL(c.baseURL)),
	}, nil
}

// ListOffers retrieves the official OpenAPI active offers catalog for a date (`/api/APIPublica/ofertas`).
func (c *Client) ListOffers(ctx context.Context, opts OffersOptions) (*OffersResult, error) {
	isoDate, cnmcDate, normType, err := ValidateOffersOptions(opts, c.Now())
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("fecha", cnmcDate)

	body, err := c.getJSON(ctx, pathPublicOffers, q, "offers")
	if err != nil {
		return nil, err
	}
	offers, rawTotal, discarded, sawNullCompany, warnings, err := decodePublicOffers(ctx, body)
	if err != nil {
		return nil, err
	}

	queryFold := foldText(opts.Query)
	filtered := make([]PublicOffer, 0, len(offers))
	for _, o := range offers {
		if normType != "" && o.OfferType != normType {
			continue
		}
		if opts.GreenOnly && (o.ElectricityDetails == nil || o.ElectricityDetails.GreenEnergy == nil || !*o.ElectricityDetails.GreenEnergy) {
			continue
		}
		if opts.NoPermanence {
			if !hasExplicitNoPermanence(o) {
				continue
			}
		}
		if queryFold != "" {
			haystack := foldText(o.OfferName + " " + o.Company + " " + o.Brand + " " + o.Description)
			if !strings.Contains(haystack, queryFold) {
				continue
			}
		}
		filtered = append(filtered, o)
	}
	page := paginateSlice(filtered, opts.Offset, opts.Limit)

	var notes []string
	if sawNullCompany {
		notes = append(notes, NullCompanyNote)
	}

	return &OffersResult{
		Date:          isoDate,
		QueryDate:     cnmcDate,
		TypeFilter:    normType,
		Query:         strings.TrimSpace(opts.Query),
		UpstreamTotal: rawTotal,
		DiscardedRows: discarded,
		TotalMatching: len(filtered),
		Offset:        opts.Offset,
		Limit:         opts.Limit,
		Count:         len(page),
		Offers:        page,
		Warnings:      warnings,
		Notes:         notes,
		Source:        makeSource("Public Energy Offers Catalog", "/api"+pathPublicOffers, EndpointTypeOpenAPI, isLoopbackBaseURL(c.baseURL)),
	}, nil
}

// hasExplicitNoPermanence verifies explicit permanence == false for every applicable supply (M08).
func hasExplicitNoPermanence(o PublicOffer) bool {
	elecFalse := o.ElectricityDetails != nil && o.ElectricityDetails.Permanence != nil && !*o.ElectricityDetails.Permanence
	elecTrue := o.ElectricityDetails != nil && o.ElectricityDetails.Permanence != nil && *o.ElectricityDetails.Permanence
	gasFalse := o.GasDetails != nil && o.GasDetails.Permanence != nil && !*o.GasDetails.Permanence
	gasTrue := o.GasDetails != nil && o.GasDetails.Permanence != nil && *o.GasDetails.Permanence

	switch o.OfferType {
	case "electricity":
		return elecFalse && !gasTrue
	case "gas":
		return gasFalse && !elecTrue
	case "combined":
		return elecFalse && gasFalse
	default:
		return false
	}
}

// ListParams retrieves official OpenAPI regulatory parameters for a date (`/api/APIPublica/parametros`).
func (c *Client) ListParams(ctx context.Context, opts ParamsOptions) (*ParamsResult, error) {
	isoDate, cnmcDate, err := ValidateParamsOptions(opts, c.Now())
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("fecha", cnmcDate)

	body, err := c.getJSON(ctx, pathPublicParams, q, "params")
	if err != nil {
		return nil, err
	}
	params, rawTotal, discarded, warnings, err := decodeRegulatoryParams(ctx, body)
	if err != nil {
		return nil, err
	}

	groupFold := foldText(opts.Group)
	filtered := make([]RegulatoryParam, 0, len(params))
	for _, p := range params {
		if groupFold != "" && !strings.Contains(foldText(p.Group), groupFold) {
			continue
		}
		if strings.TrimSpace(opts.Query) != "" && !matchesParamQuery(p, opts.Query) {
			continue
		}
		filtered = append(filtered, p)
	}
	page := paginateSlice(filtered, opts.Offset, opts.Limit)

	return &ParamsResult{
		Date:          isoDate,
		QueryDate:     cnmcDate,
		GroupFilter:   strings.TrimSpace(opts.Group),
		Query:         strings.TrimSpace(opts.Query),
		UpstreamTotal: rawTotal,
		DiscardedRows: discarded,
		TotalMatching: len(filtered),
		Offset:        opts.Offset,
		Limit:         opts.Limit,
		Count:         len(page),
		Params:        page,
		Warnings:      warnings,
		Source:        makeSource("Regulatory Parameters", "/api"+pathPublicParams, EndpointTypeOpenAPI, isLoopbackBaseURL(c.baseURL)),
	}, nil
}

// LatestPVPCDate retrieves the latest available PVPC pricing date (`/api/publico/preciosPVPC/ultimaFecha`).
func (c *Client) LatestPVPCDate(ctx context.Context) (*PVPCDateResult, error) {
	body, err := c.getRaw(ctx, pathPVPCLatestDate, nil, "pvpc-date")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dateStr, err := decodePVPCDate(body)
	if err != nil {
		return nil, err
	}
	return &PVPCDateResult{
		LatestDate: dateStr,
		Source:     makeSource("Latest PVPC Price Date", "/api"+pathPVPCLatestDate, EndpointTypePublicWeb, isLoopbackBaseURL(c.baseURL)),
	}, nil
}

// ListProvinces retrieves Spanish provinces and postal code prefixes (`/api/publico/provincias`).
func (c *Client) ListProvinces(ctx context.Context, query string) (*ProvincesResult, error) {
	if err := ValidateProvincesQuery(query); err != nil {
		return nil, err
	}
	body, err := c.getJSON(ctx, pathProvinces, nil, "provinces")
	if err != nil {
		return nil, err
	}
	provinces, err := decodeProvinces(ctx, body)
	if err != nil {
		return nil, err
	}
	total := len(provinces)
	trimmedQ := strings.TrimSpace(query)
	isNumericPrefix := isAllASCIIDigits(trimmedQ)
	qFold := foldText(trimmedQ)
	filtered := make([]Province, 0, len(provinces))
	for _, p := range provinces {
		if trimmedQ != "" {
			if isNumericPrefix {
				// M09: Match numeric queries strictly as postal prefix, never substring against 000 padding.
				if !strings.HasPrefix(p.PostalCode, trimmedQ) {
					continue
				}
			} else {
				if !strings.Contains(foldText(p.Name), qFold) {
					continue
				}
			}
		}
		filtered = append(filtered, p)
	}
	return &ProvincesResult{
		Query:     trimmedQ,
		Total:     total,
		Count:     len(filtered),
		Provinces: filtered,
		Source:    makeSource("Spanish Provinces", "/api"+pathProvinces, EndpointTypePublicWeb, isLoopbackBaseURL(c.baseURL)),
	}, nil
}

// ListProfiles retrieves standard consumption profiles (`/api/publico/listadoPerfiles`).
func (c *Client) ListProfiles(ctx context.Context) (*ProfilesResult, error) {
	body, err := c.getJSON(ctx, pathProfiles, nil, "profiles")
	if err != nil {
		return nil, err
	}
	profiles, err := decodeProfiles(ctx, body)
	if err != nil {
		return nil, err
	}
	return &ProfilesResult{
		Count:    len(profiles),
		Profiles: profiles,
		Source:   makeSource("Consumption Profiles", "/api"+pathProfiles, EndpointTypePublicWeb, isLoopbackBaseURL(c.baseURL)),
	}, nil
}

func (c *Client) getJSON(ctx context.Context, path string, query url.Values, routeLabel string) ([]byte, error) {
	body, err := c.getRaw(ctx, path, query, routeLabel)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	trimmed := trimJSONWhitespace(body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC response for %s was not valid JSON", routeLabel)}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if HasUnpairedSurrogateEscape(trimmed) {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC response for %s contained unpaired UTF-16 surrogate escape", routeLabel)}
	}
	return trimmed, nil
}

func (c *Client) getRaw(ctx context.Context, path string, query url.Values, routeLabel string) ([]byte, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultHTTPTimeout)
		defer cancel()
	}

	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		body, retryWait, err := c.doSingleGET(ctx, endpoint, routeLabel)
		if err == nil {
			return body, nil
		}
		lastErr = err

		var nr *nonRetryableError
		if errors.As(err, &nr) {
			return nil, nr.err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt == 0 {
			wait := retryWait
			if wait < 0 {
				return nil, err
			}
			if wait == 0 {
				wait = c.retryDelay
			}
			if wait > 0 {
				if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= wait {
					return nil, err
				}
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			}
		}
	}
	return nil, lastErr
}

func (c *Client) doSingleGET(ctx context.Context, endpoint, routeLabel string) ([]byte, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("failed to build request for %s", routeLabel)}}
	}
	req.Header.Set("Accept", "application/json, text/plain;q=0.9")
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, -1, ctx.Err()
		}
		var nr *nonRetryableError
		if errors.As(err, &nr) {
			return nil, -1, nr
		}
		if isMalformedRedirectError(err) {
			return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("upstream returned malformed redirect target on %s", routeLabel)}}
		}
		if isPermanentTLSError(err) {
			return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("TLS verification failed fetching %s", routeLabel)}}
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, 0, context.DeadlineExceeded
		}
		return nil, 0, &UpstreamError{Message: fmt.Sprintf("network error fetching %s", routeLabel)}
	}
	defer resp.Body.Close()

	// Classify 403/429 immediately at headers without reading body or retrying.
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		raHint, _, _ := parseRetryAfterHeaders(resp.Header.Values("Retry-After"), c.Now())
		return nil, -1, &nonRetryableError{err: &UpstreamError{
			StatusCode: resp.StatusCode,
			Blocked:    true,
			RetryAfter: raHint,
			Message:    fmt.Sprintf("CNMC blocked or rate-limited %s (HTTP %d)", routeLabel, resp.StatusCode),
		}}
	}

	if resp.StatusCode == http.StatusNotFound {
		return nil, -1, &nonRetryableError{err: &NotFoundError{
			Message: fmt.Sprintf("CNMC resource not found for %s (HTTP 404)", routeLabel),
		}}
	}

	if resp.StatusCode == http.StatusServiceUnavailable {
		raHint, wait, ok := parseRetryAfterHeaders(resp.Header.Values("Retry-After"), c.Now())
		if !ok {
			return nil, -1, &nonRetryableError{err: &UpstreamError{
				StatusCode: resp.StatusCode,
				RetryAfter: raHint,
				Message:    fmt.Sprintf("CNMC service unavailable on %s (HTTP 503)", routeLabel),
			}}
		}
		return nil, wait, &UpstreamError{
			StatusCode: resp.StatusCode,
			RetryAfter: raHint,
			Message:    fmt.Sprintf("CNMC service unavailable on %s (HTTP 503)", routeLabel),
		}
	}

	if resp.StatusCode == http.StatusInternalServerError || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
		return nil, 0, &UpstreamError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("CNMC upstream server error on %s (HTTP %d)", routeLabel, resp.StatusCode),
		}
	}

	if resp.StatusCode != http.StatusOK {
		return nil, -1, &nonRetryableError{err: &UpstreamError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("CNMC returned unexpected HTTP %d on %s", resp.StatusCode, routeLabel),
		}}
	}

	limited := io.LimitReader(resp.Body, maxResponseBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		if ctx.Err() != nil {
			return nil, -1, ctx.Err()
		}
		return nil, 0, &UpstreamError{Message: fmt.Sprintf("interrupted response reading %s", routeLabel)}
	}
	if len(body) > maxResponseBytes {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("CNMC response for %s exceeded %d-byte safety limit", routeLabel, maxResponseBytes)}}
	}
	if !utf8.Valid(body) {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("CNMC response for %s contained invalid UTF-8", routeLabel)}}
	}
	return body, 0, nil
}

func trimJSONWhitespace(b []byte) []byte {
	start := 0
	for start < len(b) && (b[start] == ' ' || b[start] == '\t' || b[start] == '\r' || b[start] == '\n') {
		start++
	}
	end := len(b)
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\r' || b[end-1] == '\n') {
		end--
	}
	return b[start:end]
}

func isMalformedRedirectError(err error) bool {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		msg := strings.ToLower(urlErr.Err.Error())
		if strings.Contains(msg, "location") || strings.Contains(msg, "invalid url escape") || strings.Contains(msg, "missing protocol scheme") || strings.Contains(msg, "invalid port") {
			return true
		}
	}
	return false
}

func isPermanentTLSError(err error) bool {
	var (
		unknownAuth x509.UnknownAuthorityError
		certInvalid x509.CertificateInvalidError
		hostErr     x509.HostnameError
		sysRootsErr x509.SystemRootsError
		constrErr   x509.ConstraintViolationError
		recHdrErr   tls.RecordHeaderError
		certVerErr  *tls.CertificateVerificationError
	)
	return errors.As(err, &unknownAuth) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &sysRootsErr) ||
		errors.As(err, &constrErr) ||
		errors.As(err, &recHdrErr) ||
		errors.As(err, &certVerErr)
}

// parseRetryAfterHeaders inspects all Retry-After header values per RFC 9110 §10.2.3.
// Absent header (len == 0) is retryable with default delay; present-but-blank, multiple/conflicting,
// invalid, or oversized (>5s) values fail closed with zero retries (L08).
func parseRetryAfterHeaders(values []string, now time.Time) (string, time.Duration, bool) {
	if len(values) == 0 {
		return "", 0, true
	}
	if len(values) > 1 {
		return "", -1, false
	}
	val := strings.TrimSpace(values[0])
	if val == "" {
		return "", -1, false
	}
	if len(val) > maxRetryAfterHintLen || HasInvalidInputText(val) {
		return "", -1, false
	}
	if isAllASCIIDigits(val) {
		secs, err := strconv.ParseUint(val, 10, 64)
		if err != nil {
			return "", -1, false
		}
		if secs > maxRetryAfterSecs {
			return val, -1, false
		}
		return val, time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(val); err == nil {
		d := t.Sub(now)
		if d < 0 {
			return val, 0, true
		}
		if d > maxRetryAfterDelay {
			return val, -1, false
		}
		return val, d, true
	}
	return "", -1, false
}
