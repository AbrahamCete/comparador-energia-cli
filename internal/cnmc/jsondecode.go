package cnmc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	maxUpstreamJSONDepth = 32
	maxComparatorRows    = 2000
	maxCatalogOfferRows  = 10000
	maxParamRows         = 10000
	maxProvinceRows      = 200
	maxProfileRows       = 500
)

// validateUpstreamJSON performs single-pass streaming validation enforcing bounded nesting depth,
// no duplicate object keys at any depth, and no trailing tokens.
func validateUpstreamJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	type frame struct {
		kind      byte
		expectKey bool
		seenKeys  map[string]struct{}
	}
	var stack []frame
	sawRoot := false

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			if !sawRoot || len(stack) != 0 {
				return fmt.Errorf("truncated JSON payload")
			}
			return nil
		}
		if err != nil {
			return err
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				if len(stack) >= maxUpstreamJSONDepth {
					return fmt.Errorf("JSON nesting depth exceeded")
				}
				sawRoot = true
				stack = append(stack, frame{
					kind:      '{',
					expectKey: true,
					seenKeys:  make(map[string]struct{}),
				})
			case '[':
				if len(stack) >= maxUpstreamJSONDepth {
					return fmt.Errorf("JSON nesting depth exceeded")
				}
				sawRoot = true
				stack = append(stack, frame{kind: '['})
			case '}':
				if len(stack) == 0 || stack[len(stack)-1].kind != '{' {
					return fmt.Errorf("mismatched closing brace")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
					stack[len(stack)-1].expectKey = true
				}
			case ']':
				if len(stack) == 0 || stack[len(stack)-1].kind != '[' {
					return fmt.Errorf("mismatched closing bracket")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
					stack[len(stack)-1].expectKey = true
				}
			default:
				return fmt.Errorf("unexpected JSON delimiter %q", delim)
			}
			continue
		}
		sawRoot = true
		if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
			top := &stack[len(stack)-1]
			if top.expectKey {
				key, ok := tok.(string)
				if !ok {
					return fmt.Errorf("expected string key")
				}
				if _, dup := top.seenKeys[key]; dup {
					return fmt.Errorf("duplicate key %q", key)
				}
				top.seenKeys[key] = struct{}{}
				top.expectKey = false
			} else {
				top.expectKey = true
			}
		}
	}
}

func decodeStrictJSON(body []byte, dst any) error {
	if err := validateUpstreamJSON(body); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON tokens")
	}
	return nil
}

func parseOptionalFloat(n *json.Number) (*float64, bool) {
	if n == nil {
		return nil, true
	}
	s := strings.TrimSpace(n.String())
	if s == "" {
		return nil, true
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, false
	}
	if v == 0 {
		v = 0
	}
	return &v, true
}

func parseOptionalInt(n *json.Number) (*int, bool) {
	if n == nil {
		return nil, true
	}
	s := strings.TrimSpace(n.String())
	if s == "" {
		return nil, true
	}
	v, err := ParseExactJSONInt64([]byte(s))
	if err != nil {
		return nil, false
	}
	iv := int(v)
	return &iv, true
}

func trimStringPtr(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

// Raw comparator response for /publico/ofertas/electricidad and /publico/ofertas/gas.
type rawComparatorEnvelope struct {
	Avisos              []string             `json:"avisos"`
	ResultadoComparador []rawComparatorOffer `json:"resultadoComparador"`
}

type rawComparatorOffer struct {
	ID                          *json.Number `json:"id"`
	IDHistorico                 *json.Number `json:"idHistorico"`
	IDComercializadora          *json.Number `json:"idComercializadora"`
	Comercializadora            *string      `json:"comercializadora"`
	Oferta                      *string      `json:"oferta"`
	TipoElectricidad            *string      `json:"tipoElectricidad"`
	TipoGas                     *string      `json:"tipoGas"`
	TipoRevision                *json.Number `json:"tipoRevision"`
	ImportePrimerAnio           *json.Number `json:"importePrimerAnio"`
	ImporteSegundoAnio          *json.Number `json:"importeSegundoAnio"`
	Validez                     *string      `json:"validez"`
	ServiciosAdicionales        *bool        `json:"serviciosAdicionales"`
	TipoServicioAdicional       *string      `json:"tipoServicioAdicional"`
	Penalizacion                *bool        `json:"penalizacion"`
	ImporteEstimadoPenalizacion *json.Number `json:"importeEstimadoPenalizacion"`
	Verde                       *bool        `json:"verde"`
	UnicaFranja                 *string      `json:"unicaFranja"`
	Tarifa                      *json.Number `json:"tarifa"`
	Autoconsumo                 *bool        `json:"autoconsumo"`
}

func decodeComparatorEnvelope(body []byte, routeLabel string) ([]ComparatorOffer, []string, []string, error) {
	if len(body) == 0 || body[0] != '{' {
		return nil, nil, nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s endpoint did not return a JSON object", routeLabel)}
	}
	var env rawComparatorEnvelope
	if err := decodeStrictJSON(body, &env); err != nil {
		return nil, nil, nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s endpoint returned invalid JSON: %s", routeLabel, err.Error())}
	}
	if len(env.ResultadoComparador) > maxComparatorRows {
		return nil, nil, nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s response exceeded %d-row safety limit", routeLabel, maxComparatorRows)}
	}

	var upstreamWarnings []string
	for _, a := range env.Avisos {
		if t := strings.TrimSpace(a); t != "" {
			upstreamWarnings = append(upstreamWarnings, t)
		}
	}

	var warnings []string
	offers := make([]ComparatorOffer, 0, len(env.ResultadoComparador))
	unusable := 0

	for _, r := range env.ResultadoComparador {
		name := trimStringPtr(r.Oferta)
		if name == "" {
			unusable++
			continue
		}
		id, okID := parseOptionalInt(r.ID)
		histID, okHist := parseOptionalInt(r.IDHistorico)
		suppID, okSupp := parseOptionalInt(r.IDComercializadora)
		revType, okRev := parseOptionalInt(r.TipoRevision)
		tarCode, okTar := parseOptionalInt(r.Tarifa)
		firstYr, okFirst := parseOptionalFloat(r.ImportePrimerAnio)
		secondYr, okSecond := parseOptionalFloat(r.ImporteSegundoAnio)
		penEUR, okPen := parseOptionalFloat(r.ImporteEstimadoPenalizacion)
		if !okID || !okHist || !okSupp || !okRev || !okTar || !okFirst || !okSecond || !okPen {
			unusable++
			continue
		}

		offers = append(offers, ComparatorOffer{
			ID:                     id,
			HistoryID:              histID,
			SupplierID:             suppID,
			Supplier:               trimStringPtr(r.Comercializadora),
			OfferName:              name,
			ElectricityType:        trimStringPtr(r.TipoElectricidad),
			GasType:                trimStringPtr(r.TipoGas),
			FirstYearEUR:           firstYr,
			SecondYearEUR:          secondYr,
			Validity:               trimStringPtr(r.Validez),
			AdditionalServices:     r.ServiciosAdicionales,
			AdditionalServicesType: trimStringPtr(r.TipoServicioAdicional),
			HasPenalty:             r.Penalizacion,
			EstimatedPenaltyEUR:    penEUR,
			GreenEnergy:            r.Verde,
			SinglePeriod:           trimStringPtr(r.UnicaFranja),
			TariffCode:             tarCode,
			SelfConsumption:        r.Autoconsumo,
			RevisionType:           revType,
		})
	}

	if len(env.ResultadoComparador) > 0 && len(offers) == 0 {
		return nil, nil, nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s response contained %d unusable offer rows", routeLabel, unusable)}
	}
	if unusable > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d unusable upstream offer rows with missing offer name or invalid numbers", unusable))
	}
	return offers, upstreamWarnings, warnings, nil
}

// Raw OpenAPI /APIPublica/ofertas structs.
type rawPublicOffer struct {
	NombreEmpresa         *string             `json:"nombreEmpresa"`
	NombreMarca           *string             `json:"nombreMarca"`
	NombreOferta          *string             `json:"nombreOferta"`
	TipoOferta            *string             `json:"tipoOferta"`
	Estado                *string             `json:"estado"`
	Territorio            *string             `json:"territorio"`
	FechaDesde            *string             `json:"fechaDesde"`
	FechaHasta            *string             `json:"fechaHasta"`
	Descripcion           *string             `json:"descripcion"`
	InfoRevision          *string             `json:"infoRevision"`
	WebOferta             *string             `json:"webOferta"`
	WebContrato           *string             `json:"webContrato"`
	ServiciosObligatorios *bool               `json:"serviciosObligatorios"`
	Limitada              *string             `json:"limitada"`
	Periodos              []json.RawMessage   `json:"periodos"`
	Electricidad          *rawPublicOfferElec `json:"electricidad"`
	Gas                   *rawPublicOfferGas  `json:"gas"`
}

type rawPublicOfferElec struct {
	PotenciaContratadaMinima *json.Number `json:"potenciaContratadaMinima"`
	PotenciaContratadaMaxima *json.Number `json:"potenciaContratadaMaxima"`
	ConsumoEnergiaMinimo     *json.Number `json:"consumoEnergiaMinimo"`
	ConsumoEnergiaMaximo     *json.Number `json:"consumoEnergiaMaximo"`
	EnergiaVerde             *bool        `json:"energiaVerde"`
	TipoPlanElectricidad     *string      `json:"tipoPlanElectricidad"`
	PermanenciaElec          *bool        `json:"permanenciaElec"`
}

type rawPublicOfferGas struct {
	ConsumoGasMinimo  *json.Number `json:"consumoGasMinimo"`
	ConsumoGasMaximo  *json.Number `json:"consumoGasMaximo"`
	TipoPlanGas       *string      `json:"tipoPlanGas"`
	PermanenciaGas    *bool        `json:"permanenciaGas"`
	PermanenciaGasMax *json.Number `json:"permanenciaGasMax"`
}

func decodePublicOffers(body []byte) ([]PublicOffer, bool, []string, error) {
	if len(body) == 0 || body[0] != '[' {
		return nil, false, nil, &UpstreamError{Message: "CNMC offers endpoint did not return a JSON array"}
	}
	var rawRows []rawPublicOffer
	if err := decodeStrictJSON(body, &rawRows); err != nil {
		return nil, false, nil, &UpstreamError{Message: "CNMC offers endpoint returned invalid JSON: " + err.Error()}
	}
	if len(rawRows) > maxCatalogOfferRows {
		return nil, false, nil, &UpstreamError{Message: fmt.Sprintf("CNMC offers response exceeded %d-row safety limit", maxCatalogOfferRows)}
	}

	offers := make([]PublicOffer, 0, len(rawRows))
	unusable := 0
	sawNullCompany := false

	for _, r := range rawRows {
		name := trimStringPtr(r.NombreOferta)
		if name == "" {
			unusable++
			continue
		}
		company := trimStringPtr(r.NombreEmpresa)
		if company == "" {
			sawNullCompany = true
		}

		var elecDetails *PublicOfferElectricity
		if r.Electricidad != nil {
			minP, ok1 := parseOptionalFloat(r.Electricidad.PotenciaContratadaMinima)
			maxP, ok2 := parseOptionalFloat(r.Electricidad.PotenciaContratadaMaxima)
			minC, ok3 := parseOptionalFloat(r.Electricidad.ConsumoEnergiaMinimo)
			maxC, ok4 := parseOptionalFloat(r.Electricidad.ConsumoEnergiaMaximo)
			if !ok1 || !ok2 || !ok3 || !ok4 {
				unusable++
				continue
			}
			elecDetails = &PublicOfferElectricity{
				MinPowerKW:        minP,
				MaxPowerKW:        maxP,
				MinConsumptionKWh: minC,
				MaxConsumptionKWh: maxC,
				GreenEnergy:       r.Electricidad.EnergiaVerde,
				PlanType:          trimStringPtr(r.Electricidad.TipoPlanElectricidad),
				Permanence:        r.Electricidad.PermanenciaElec,
			}
		}

		var gasDetails *PublicOfferGas
		if r.Gas != nil {
			minC, ok1 := parseOptionalFloat(r.Gas.ConsumoGasMinimo)
			maxC, ok2 := parseOptionalFloat(r.Gas.ConsumoGasMaximo)
			pMax, ok3 := parseOptionalFloat(r.Gas.PermanenciaGasMax)
			if !ok1 || !ok2 || !ok3 {
				unusable++
				continue
			}
			gasDetails = &PublicOfferGas{
				MinConsumptionKWh: minC,
				MaxConsumptionKWh: maxC,
				PlanType:          trimStringPtr(r.Gas.TipoPlanGas),
				Permanence:        r.Gas.PermanenciaGas,
				PermanenceMaxEUR:  pMax,
			}
		}

		rawType := trimStringPtr(r.TipoOferta)
		offers = append(offers, PublicOffer{
			Company:            company,
			Brand:              trimStringPtr(r.NombreMarca),
			OfferName:          name,
			OfferType:          normalizeUpstreamOfferType(rawType),
			OfferTypeRaw:       rawType,
			Status:             trimStringPtr(r.Estado),
			Territory:          trimStringPtr(r.Territorio),
			ValidFrom:          trimStringPtr(r.FechaDesde),
			ValidTo:            trimStringPtr(r.FechaHasta),
			Description:        trimStringPtr(r.Descripcion),
			PriceRevisionInfo:  trimStringPtr(r.InfoRevision),
			OfferURL:           trimStringPtr(r.WebOferta),
			ContractURL:        trimStringPtr(r.WebContrato),
			MandatoryServices:  r.ServiciosObligatorios,
			Eligibility:        trimStringPtr(r.Limitada),
			PeriodCount:        len(r.Periodos),
			ElectricityDetails: elecDetails,
			GasDetails:         gasDetails,
		})
	}

	if len(rawRows) > 0 && len(offers) == 0 {
		return nil, false, nil, &UpstreamError{Message: fmt.Sprintf("CNMC offers response contained %d unusable offer rows", unusable)}
	}
	var warnings []string
	if unusable > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d unusable upstream offer rows", unusable))
	}
	return offers, sawNullCompany, warnings, nil
}

// Raw OpenAPI /APIPublica/parametros struct.
type rawRegulatoryParam struct {
	Grupo       *string `json:"grupo"`
	Nombre      *string `json:"nombre"`
	Valor       *string `json:"valor"`
	FechaInicio *string `json:"fechaInicio"`
	FechaFin    *string `json:"fechaFin"`
}

func decodeRegulatoryParams(body []byte) ([]RegulatoryParam, []string, error) {
	if len(body) == 0 || body[0] != '[' {
		return nil, nil, &UpstreamError{Message: "CNMC parameters endpoint did not return a JSON array"}
	}
	var rawRows []rawRegulatoryParam
	if err := decodeStrictJSON(body, &rawRows); err != nil {
		return nil, nil, &UpstreamError{Message: "CNMC parameters endpoint returned invalid JSON: " + err.Error()}
	}
	if len(rawRows) > maxParamRows {
		return nil, nil, &UpstreamError{Message: fmt.Sprintf("CNMC parameters response exceeded %d-row safety limit", maxParamRows)}
	}

	params := make([]RegulatoryParam, 0, len(rawRows))
	unusable := 0
	for _, r := range rawRows {
		name := trimStringPtr(r.Nombre)
		if name == "" {
			unusable++
			continue
		}
		valRaw := trimStringPtr(r.Valor)
		valNum, _ := ParseSpanishFloat(valRaw)
		params = append(params, RegulatoryParam{
			Group:        trimStringPtr(r.Grupo),
			Name:         name,
			ValueRaw:     valRaw,
			ValueNumeric: valNum,
			StartDate:    trimStringPtr(r.FechaInicio),
			EndDate:      trimStringPtr(r.FechaFin),
		})
	}
	if len(rawRows) > 0 && len(params) == 0 {
		return nil, nil, &UpstreamError{Message: fmt.Sprintf("CNMC parameters response contained %d unusable rows", unusable)}
	}
	var warnings []string
	if unusable > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d unusable upstream parameter rows", unusable))
	}
	return params, warnings, nil
}

// decodePVPCDate parses /publico/preciosPVPC/ultimaFecha which may arrive as plain text
// `2026-12-17` or as a JSON string `"2026-12-17"`.
func decodePVPCDate(body []byte) (string, error) {
	trimmed := trimJSONWhitespace(body)
	if len(trimmed) == 0 {
		return "", &UpstreamError{Message: "CNMC PVPC date endpoint returned an empty body"}
	}
	var candidate string
	if trimmed[0] == '"' {
		if !json.Valid(trimmed) || HasUnpairedSurrogateEscape(trimmed) {
			return "", &UpstreamError{Message: "CNMC PVPC date endpoint returned invalid JSON string"}
		}
		if err := json.Unmarshal(trimmed, &candidate); err != nil {
			return "", &UpstreamError{Message: "CNMC PVPC date endpoint returned invalid JSON string"}
		}
		candidate = strings.TrimSpace(candidate)
	} else {
		candidate = string(trimmed)
	}
	if len(candidate) != 10 {
		return "", &UpstreamError{Message: "CNMC PVPC date endpoint did not return a valid YYYY-MM-DD date"}
	}
	parsed, err := time.Parse("2006-01-02", candidate)
	if err != nil || parsed.Format("2006-01-02") != candidate {
		return "", &UpstreamError{Message: "CNMC PVPC date endpoint returned an invalid calendar date"}
	}
	return candidate, nil
}

type rawProvince struct {
	CP        *string `json:"cp"`
	Provincia *string `json:"provincia"`
}

func decodeProvinces(body []byte) ([]Province, error) {
	if len(body) == 0 || body[0] != '[' {
		return nil, &UpstreamError{Message: "CNMC provinces endpoint did not return a JSON array"}
	}
	var rawRows []rawProvince
	if err := decodeStrictJSON(body, &rawRows); err != nil {
		return nil, &UpstreamError{Message: "CNMC provinces endpoint returned invalid JSON: " + err.Error()}
	}
	if len(rawRows) > maxProvinceRows {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC provinces response exceeded %d-row safety limit", maxProvinceRows)}
	}
	provinces := make([]Province, 0, len(rawRows))
	for _, r := range rawRows {
		cp := trimStringPtr(r.CP)
		name := trimStringPtr(r.Provincia)
		if cp == "" || name == "" {
			return nil, &UpstreamError{Message: "CNMC provinces endpoint returned row missing cp or provincia"}
		}
		prefix := cp
		if len(cp) >= 2 {
			prefix = cp[:2]
		}
		provinces = append(provinces, Province{
			PostalCode:       cp,
			PostalCodePrefix: prefix,
			Name:             name,
		})
	}
	if len(provinces) == 0 {
		return nil, &UpstreamError{Message: "CNMC provinces endpoint returned an empty list"}
	}
	return provinces, nil
}

type rawProfile struct {
	ID           *json.Number `json:"id"`
	NombrePerfil *string      `json:"nombrePerfil"`
	Descripcion  *string      `json:"descripcion"`
	ConsumoAnual *json.Number `json:"consumoAnual"`
}

func decodeProfiles(body []byte) ([]ConsumptionProfile, error) {
	if len(body) == 0 || body[0] != '[' {
		return nil, &UpstreamError{Message: "CNMC profiles endpoint did not return a JSON array"}
	}
	var rawRows []rawProfile
	if err := decodeStrictJSON(body, &rawRows); err != nil {
		return nil, &UpstreamError{Message: "CNMC profiles endpoint returned invalid JSON: " + err.Error()}
	}
	if len(rawRows) > maxProfileRows {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC profiles response exceeded %d-row safety limit", maxProfileRows)}
	}
	profiles := make([]ConsumptionProfile, 0, len(rawRows))
	for _, r := range rawRows {
		name := trimStringPtr(r.NombrePerfil)
		if name == "" {
			return nil, &UpstreamError{Message: "CNMC profiles endpoint returned row missing nombrePerfil"}
		}
		id, okID := parseOptionalInt(r.ID)
		cons, okCons := parseOptionalFloat(r.ConsumoAnual)
		if !okID || !okCons {
			return nil, &UpstreamError{Message: "CNMC profiles endpoint returned invalid numeric fields"}
		}
		profiles = append(profiles, ConsumptionProfile{
			ID:                id,
			Name:              name,
			Description:       trimStringPtr(r.Descripcion),
			AnnualConsumption: cons,
		})
	}
	return profiles, nil
}
