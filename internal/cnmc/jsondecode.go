package cnmc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

const (
	maxUpstreamJSONDepth   = 32
	maxComparatorRows      = 2000
	maxCatalogOfferRows    = 10000
	maxParamRows           = 10000
	maxProvinceRows        = 200
	maxProfileRows         = 500
	maxNestedArrayElements = 2000
	maxObjectKeys          = 256
	maxTotalElements       = 200000
	maxDecodeErrLen        = 240
)

type streamLimits struct {
	maxRootArray     int
	namedArrayKey    string
	maxNamedArray    int
	maxNestedArray   int
	maxTotalElements int
}

// validateUpstreamJSONWithLimits performs single-pass streaming validation BEFORE any typed
// slice/struct allocation: enforces bounded nesting depth, per-object key caps, duplicate-key
// rejection (without leaking raw key strings), per-array & total element caps, and cancellation.
func validateUpstreamJSONWithLimits(ctx context.Context, raw []byte, lim streamLimits) error {
	if lim.maxNestedArray <= 0 {
		lim.maxNestedArray = maxNestedArrayElements
	}
	if lim.maxTotalElements <= 0 {
		lim.maxTotalElements = maxTotalElements
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	type frame struct {
		kind        byte
		expectKey   bool
		seenKeys    map[string]struct{}
		pendingKey  string
		elemCount   int
		elemLimit   int
		limitReason string
	}
	var stack []frame
	sawRoot := false
	totalElems := 0
	tokensSeen := 0

	for {
		if ctx != nil && tokensSeen&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if !sawRoot || len(stack) != 0 {
				return errors.New("truncated JSON payload")
			}
			return nil
		}
		if err != nil {
			return errors.New("malformed JSON syntax")
		}
		if sawRoot && len(stack) == 0 {
			return errors.New("unexpected trailing JSON tokens")
		}
		tokensSeen++

		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				if len(stack) >= maxUpstreamJSONDepth {
					return errors.New("JSON nesting depth exceeded")
				}
				if len(stack) > 0 && stack[len(stack)-1].kind == '[' {
					arr := &stack[len(stack)-1]
					arr.elemCount++
					totalElems++
					if arr.elemLimit > 0 && arr.elemCount > arr.elemLimit {
						return errors.New(arr.limitReason)
					}
					if totalElems > lim.maxTotalElements {
						return errors.New("JSON total element safety limit exceeded")
					}
				}
				sawRoot = true
				stack = append(stack, frame{
					kind:      '{',
					expectKey: true,
					seenKeys:  make(map[string]struct{}),
				})
			case '[':
				if len(stack) >= maxUpstreamJSONDepth {
					return errors.New("JSON nesting depth exceeded")
				}
				elemLimit := lim.maxNestedArray
				limitReason := "JSON nested array exceeded element safety limit"
				if len(stack) == 0 && lim.maxRootArray > 0 {
					elemLimit = lim.maxRootArray
					limitReason = fmt.Sprintf("response exceeded %d-row safety limit", lim.maxRootArray)
				} else if len(stack) == 1 && stack[0].kind == '{' && lim.namedArrayKey != "" && stack[0].pendingKey == lim.namedArrayKey && lim.maxNamedArray > 0 {
					elemLimit = lim.maxNamedArray
					limitReason = fmt.Sprintf("response exceeded %d-row safety limit", lim.maxNamedArray)
				} else if len(stack) > 0 && stack[len(stack)-1].kind == '[' {
					arr := &stack[len(stack)-1]
					arr.elemCount++
					totalElems++
					if arr.elemLimit > 0 && arr.elemCount > arr.elemLimit {
						return errors.New(arr.limitReason)
					}
					if totalElems > lim.maxTotalElements {
						return errors.New("JSON total element safety limit exceeded")
					}
				}
				sawRoot = true
				stack = append(stack, frame{
					kind:        '[',
					elemLimit:   elemLimit,
					limitReason: limitReason,
				})
			case '}':
				if len(stack) == 0 || stack[len(stack)-1].kind != '{' {
					return errors.New("mismatched closing brace")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
					stack[len(stack)-1].expectKey = true
					stack[len(stack)-1].pendingKey = ""
				}
			case ']':
				if len(stack) == 0 || stack[len(stack)-1].kind != '[' {
					return errors.New("mismatched closing bracket")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
					stack[len(stack)-1].expectKey = true
					stack[len(stack)-1].pendingKey = ""
				}
			default:
				return errors.New("unexpected JSON delimiter")
			}
			continue
		}

		sawRoot = true
		if len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.kind == '{' {
				if top.expectKey {
					key, ok := tok.(string)
					if !ok {
						return errors.New("expected string object key")
					}
					if _, dup := top.seenKeys[key]; dup {
						return fmt.Errorf("duplicate object key at depth %d", len(stack))
					}
					if len(top.seenKeys) >= maxObjectKeys {
						return errors.New("JSON object exceeded key safety limit")
					}
					top.seenKeys[key] = struct{}{}
					top.pendingKey = key
					top.expectKey = false
				} else {
					top.expectKey = true
					top.pendingKey = ""
				}
			} else if top.kind == '[' {
				top.elemCount++
				totalElems++
				if top.elemLimit > 0 && top.elemCount > top.elemLimit {
					return errors.New(top.limitReason)
				}
				if totalElems > lim.maxTotalElements {
					return errors.New("JSON total element safety limit exceeded")
				}
			}
		}
	}
}

func boundedErrorText(msg string) string {
	if len(msg) <= maxDecodeErrLen {
		return msg
	}
	return msg[:maxDecodeErrLen]
}

// decodeExactObject decodes a JSON object strictly matching known canonical keys by exact case,
// rejecting case-insensitive aliases of any known key while ignoring unrelated extension fields.
func decodeExactObject(raw json.RawMessage, knownLower map[string]string, handle func(key string, val json.RawMessage) error) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("expected JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return errors.New("malformed JSON object")
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return errors.New("expected JSON object")
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return errors.New("malformed JSON object key")
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("expected string object key")
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return errors.New("malformed JSON object value")
		}
		if canon, isKnown := knownLower[strings.ToLower(key)]; isKnown {
			if key != canon {
				return fmt.Errorf("ambiguous case-alias field for %s", canon)
			}
			if err := handle(canon, val); err != nil {
				return err
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return errors.New("malformed JSON object")
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return errors.New("unterminated JSON object")
	}
	return nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(trimJSONWhitespace(raw), []byte("null"))
}

func decodeOptionalStringField(raw json.RawMessage, field string) (*string, error) {
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	if t[0] != '"' {
		return nil, fmt.Errorf("invalid string field %s", field)
	}
	var s string
	if err := json.Unmarshal(t, &s); err != nil {
		return nil, fmt.Errorf("invalid string field %s", field)
	}
	return &s, nil
}

func decodeOptionalBoolField(raw json.RawMessage, field string) (*bool, error) {
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	if bytes.Equal(t, []byte("true")) {
		v := true
		return &v, nil
	}
	if bytes.Equal(t, []byte("false")) {
		v := false
		return &v, nil
	}
	return nil, fmt.Errorf("invalid boolean field %s", field)
}

func decodeOptionalNumberToken(raw json.RawMessage, field string) (*json.Number, error) {
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	if t[0] == '"' || !isStrictJSONNumber(t) {
		return nil, fmt.Errorf("invalid numeric field %s", field)
	}
	n := json.Number(string(t))
	return &n, nil
}

func decodeOptionalStringSlice(raw json.RawMessage, field string) ([]string, error) {
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	if t[0] != '[' {
		return nil, fmt.Errorf("invalid string array field %s", field)
	}
	var items []string
	if err := json.Unmarshal(t, &items); err != nil {
		return nil, fmt.Errorf("invalid string array field %s", field)
	}
	return items, nil
}

// countJSONArrayElements streams a JSON array and counts elements without retaining raw messages.
func countJSONArrayElements(raw json.RawMessage, field string) (int, error) {
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return 0, nil
	}
	if t[0] != '[' {
		return 0, fmt.Errorf("invalid array field %s", field)
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	tok, err := dec.Token()
	if err != nil {
		return 0, fmt.Errorf("invalid array field %s", field)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return 0, fmt.Errorf("invalid array field %s", field)
	}
	count := 0
	for dec.More() {
		var discard any
		if err := dec.Decode(&discard); err != nil {
			return 0, fmt.Errorf("invalid array element in %s", field)
		}
		count++
		if count > maxNestedArrayElements {
			return 0, fmt.Errorf("array field %s exceeded safety limit", field)
		}
	}
	return count, nil
}

// parseOptionalFloat validates strict JSON number syntax and rejects nonzero underflow to zero (M04).
func parseOptionalFloat(n *json.Number) (*float64, bool) {
	if n == nil {
		return nil, true
	}
	s := strings.TrimSpace(n.String())
	if s == "" {
		return nil, true
	}
	_, v, err := ParseBoundedJSONDecimal([]byte(s))
	if err != nil {
		return nil, false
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

var (
	comparatorEnvelopeKnownKeys = map[string]string{
		"avisos":              "avisos",
		"resultadocomparador": "resultadoComparador",
		"errorgestor":         "errorGestor",
		"consumo1":            "consumo1",
		"consumo2":            "consumo2",
		"consumo3":            "consumo3",
	}

	comparatorOfferKnownKeys = map[string]string{
		"id":                          "id",
		"idhistorico":                 "idHistorico",
		"idcomercializadora":          "idComercializadora",
		"comercializadora":            "comercializadora",
		"oferta":                      "oferta",
		"tipoelectricidad":            "tipoElectricidad",
		"tipogas":                     "tipoGas",
		"tiporevision":                "tipoRevision",
		"importeprimeranio":           "importePrimerAnio",
		"importesegundoanio":          "importeSegundoAnio",
		"validez":                     "validez",
		"serviciosadicionales":        "serviciosAdicionales",
		"tiposervicioadicional":       "tipoServicioAdicional",
		"penalizacion":                "penalizacion",
		"importeestimadopenalizacion": "importeEstimadoPenalizacion",
		"verde":                       "verde",
		"unicafranja":                 "unicaFranja",
		"tarifa":                      "tarifa",
		"autoconsumo":                 "autoconsumo",
	}

	publicOfferKnownKeys = map[string]string{
		"nombreempresa":         "nombreEmpresa",
		"nombremarca":           "nombreMarca",
		"nombreoferta":          "nombreOferta",
		"tipooferta":            "tipoOferta",
		"estado":                "estado",
		"territorio":            "territorio",
		"fechadesde":            "fechaDesde",
		"fechahasta":            "fechaHasta",
		"descripcion":           "descripcion",
		"inforevision":          "infoRevision",
		"weboferta":             "webOferta",
		"webcontrato":           "webContrato",
		"serviciosobligatorios": "serviciosObligatorios",
		"limitada":              "limitada",
		"periodos":              "periodos",
		"electricidad":          "electricidad",
		"gas":                   "gas",
	}

	publicOfferElecKnownKeys = map[string]string{
		"potenciacontratadaminima": "potenciaContratadaMinima",
		"potenciacontratadamaxima": "potenciaContratadaMaxima",
		"consumoenergiaminimo":     "consumoEnergiaMinimo",
		"consumoenergiamaximo":     "consumoEnergiaMaximo",
		"energiaverde":             "energiaVerde",
		"tipoplanelectricidad":     "tipoPlanElectricidad",
		"permanenciaelec":          "permanenciaElec",
	}

	publicOfferGasKnownKeys = map[string]string{
		"consumogasminimo":  "consumoGasMinimo",
		"consumogasmaximo":  "consumoGasMaximo",
		"tipoplangas":       "tipoPlanGas",
		"permanenciagas":    "permanenciaGas",
		"permanenciagasmax": "permanenciaGasMax",
	}

	regulatoryParamKnownKeys = map[string]string{
		"grupo":       "grupo",
		"nombre":      "nombre",
		"valor":       "valor",
		"fechainicio": "fechaInicio",
		"fechafin":    "fechaFin",
	}

	provinceKnownKeys = map[string]string{
		"cp":        "cp",
		"provincia": "provincia",
	}

	profileKnownKeys = map[string]string{
		"id":           "id",
		"nombreperfil": "nombrePerfil",
		"descripcion":  "descripcion",
		"consumoanual": "consumoAnual",
	}
)

type rawComparatorOffer struct {
	ID                          *json.Number
	IDHistorico                 *json.Number
	IDComercializadora          *json.Number
	Comercializadora            *string
	Oferta                      *string
	TipoElectricidad            *string
	TipoGas                     *string
	TipoRevision                *json.Number
	ImportePrimerAnio           *json.Number
	ImporteSegundoAnio          *json.Number
	Validez                     *string
	ServiciosAdicionales        *bool
	TipoServicioAdicional       *string
	Penalizacion                *bool
	ImporteEstimadoPenalizacion *json.Number
	Verde                       *bool
	UnicaFranja                 *string
	Tarifa                      *json.Number
	Autoconsumo                 *bool
}

func decodeRawComparatorOffer(raw json.RawMessage) (rawComparatorOffer, error) {
	var r rawComparatorOffer
	err := decodeExactObject(raw, comparatorOfferKnownKeys, func(key string, val json.RawMessage) error {
		var err error
		switch key {
		case "id":
			r.ID, err = decodeOptionalNumberToken(val, key)
		case "idHistorico":
			r.IDHistorico, err = decodeOptionalNumberToken(val, key)
		case "idComercializadora":
			r.IDComercializadora, err = decodeOptionalNumberToken(val, key)
		case "comercializadora":
			r.Comercializadora, err = decodeOptionalStringField(val, key)
		case "oferta":
			r.Oferta, err = decodeOptionalStringField(val, key)
		case "tipoElectricidad":
			r.TipoElectricidad, err = decodeOptionalStringField(val, key)
		case "tipoGas":
			r.TipoGas, err = decodeOptionalStringField(val, key)
		case "tipoRevision":
			r.TipoRevision, err = decodeOptionalNumberToken(val, key)
		case "importePrimerAnio":
			r.ImportePrimerAnio, err = decodeOptionalNumberToken(val, key)
		case "importeSegundoAnio":
			r.ImporteSegundoAnio, err = decodeOptionalNumberToken(val, key)
		case "validez":
			r.Validez, err = decodeOptionalStringField(val, key)
		case "serviciosAdicionales":
			r.ServiciosAdicionales, err = decodeOptionalBoolField(val, key)
		case "tipoServicioAdicional":
			r.TipoServicioAdicional, err = decodeOptionalStringField(val, key)
		case "penalizacion":
			r.Penalizacion, err = decodeOptionalBoolField(val, key)
		case "importeEstimadoPenalizacion":
			r.ImporteEstimadoPenalizacion, err = decodeOptionalNumberToken(val, key)
		case "verde":
			r.Verde, err = decodeOptionalBoolField(val, key)
		case "unicaFranja":
			r.UnicaFranja, err = decodeOptionalStringField(val, key)
		case "tarifa":
			r.Tarifa, err = decodeOptionalNumberToken(val, key)
		case "autoconsumo":
			r.Autoconsumo, err = decodeOptionalBoolField(val, key)
		}
		return err
	})
	return r, err
}

type decodedComparatorEnvelope struct {
	Offers               []ComparatorOffer
	RawTotal             int
	Discarded            int
	UpstreamWarnings     []string
	Warnings             []string
	EffectiveConsumption *EffectiveConsumptionEcho
}

func decodeComparatorEnvelope(ctx context.Context, body []byte, routeLabel string) (*decodedComparatorEnvelope, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(body) == 0 || body[0] != '{' {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s endpoint did not return a JSON object", routeLabel)}
	}
	if err := validateUpstreamJSONWithLimits(ctx, body, streamLimits{
		namedArrayKey:    "resultadoComparador",
		maxNamedArray:    maxComparatorRows,
		maxNestedArray:   maxNestedArrayElements,
		maxTotalElements: maxTotalElements,
	}); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &UpstreamError{Message: boundedErrorText(fmt.Sprintf("CNMC %s endpoint returned invalid JSON: %s", routeLabel, err.Error()))}
	}

	var (
		avisos      []string
		errorGestor *string
		hasResult   bool
		resultRaw   json.RawMessage
		c1Num       *json.Number
		c2Num       *json.Number
		c3Num       *json.Number
	)
	if err := decodeExactObject(body, comparatorEnvelopeKnownKeys, func(key string, val json.RawMessage) error {
		var err error
		switch key {
		case "avisos":
			avisos, err = decodeOptionalStringSlice(val, key)
		case "errorGestor":
			errorGestor, err = decodeOptionalStringField(val, key)
		case "resultadoComparador":
			hasResult = true
			resultRaw = val
		case "consumo1":
			c1Num, err = decodeOptionalNumberToken(val, key)
		case "consumo2":
			c2Num, err = decodeOptionalNumberToken(val, key)
		case "consumo3":
			c3Num, err = decodeOptionalNumberToken(val, key)
		}
		return err
	}); err != nil {
		return nil, &UpstreamError{Message: boundedErrorText(fmt.Sprintf("CNMC %s endpoint returned invalid JSON: %s", routeLabel, err.Error()))}
	}

	// H04: Non-empty errorGestor indicates an upstream calculation/domain failure.
	if trimStringPtr(errorGestor) != "" {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s calculation failed (upstream errorGestor)", routeLabel)}
	}
	// H04: resultadoComparador must be an explicit JSON array (missing or null is an error, [] is honest empty).
	resTrim := trimJSONWhitespace(resultRaw)
	if !hasResult || len(resTrim) == 0 || resTrim[0] != '[' {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s response missing resultadoComparador array", routeLabel)}
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(resTrim, &rawItems); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s response contained invalid resultadoComparador array", routeLabel)}
	}
	if len(rawItems) > maxComparatorRows {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s response exceeded %d-row safety limit", routeLabel, maxComparatorRows)}
	}

	var upstreamWarnings []string
	for _, a := range avisos {
		if t := strings.TrimSpace(a); t != "" {
			upstreamWarnings = append(upstreamWarnings, t)
		}
	}

	var effCons *EffectiveConsumptionEcho
	c1, okC1 := parseOptionalFloat(c1Num)
	c2, okC2 := parseOptionalFloat(c2Num)
	c3, okC3 := parseOptionalFloat(c3Num)
	if okC1 && okC2 && okC3 && (c1 != nil || c2 != nil || c3 != nil) {
		eff := &EffectiveConsumptionEcho{P1KWh: c1, P2KWh: c2, P3KWh: c3}
		if c1 != nil && c2 != nil && c3 != nil {
			sum := *c1 + *c2 + *c3
			eff.AnnualKWh = &sum
		}
		effCons = eff
	}

	var warnings []string
	offers := make([]ComparatorOffer, 0, len(rawItems))
	unusable := 0

	for idx, itemRaw := range rawItems {
		if ctx != nil && idx&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		r, err := decodeRawComparatorOffer(itemRaw)
		if err != nil {
			return nil, &UpstreamError{Message: boundedErrorText(fmt.Sprintf("CNMC %s endpoint returned invalid JSON: %s", routeLabel, err.Error()))}
		}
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

	if len(rawItems) > 0 && len(offers) == 0 {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC %s response contained %d unusable offer rows", routeLabel, unusable)}
	}
	if unusable > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d unusable upstream offer rows with missing offer name or invalid numbers", unusable))
	}
	return &decodedComparatorEnvelope{
		Offers:               offers,
		RawTotal:             len(rawItems),
		Discarded:            unusable,
		UpstreamWarnings:     upstreamWarnings,
		Warnings:             warnings,
		EffectiveConsumption: effCons,
	}, nil
}

type rawPublicOffer struct {
	NombreEmpresa         *string
	NombreMarca           *string
	NombreOferta          *string
	TipoOferta            *string
	Estado                *string
	Territorio            *string
	FechaDesde            *string
	FechaHasta            *string
	Descripcion           *string
	InfoRevision          *string
	WebOferta             *string
	WebContrato           *string
	ServiciosObligatorios *bool
	Limitada              *string
	PeriodCount           int
	Electricidad          *rawPublicOfferElec
	Gas                   *rawPublicOfferGas
}

type rawPublicOfferElec struct {
	PotenciaContratadaMinima *json.Number
	PotenciaContratadaMaxima *json.Number
	ConsumoEnergiaMinimo     *json.Number
	ConsumoEnergiaMaximo     *json.Number
	EnergiaVerde             *bool
	TipoPlanElectricidad     *string
	PermanenciaElec          *bool
}

type rawPublicOfferGas struct {
	ConsumoGasMinimo  *json.Number
	ConsumoGasMaximo  *json.Number
	TipoPlanGas       *string
	PermanenciaGas    *bool
	PermanenciaGasMax *json.Number
}

func decodeRawPublicOfferElec(raw json.RawMessage) (*rawPublicOfferElec, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	var e rawPublicOfferElec
	err := decodeExactObject(raw, publicOfferElecKnownKeys, func(key string, val json.RawMessage) error {
		var err error
		switch key {
		case "potenciaContratadaMinima":
			e.PotenciaContratadaMinima, err = decodeOptionalNumberToken(val, key)
		case "potenciaContratadaMaxima":
			e.PotenciaContratadaMaxima, err = decodeOptionalNumberToken(val, key)
		case "consumoEnergiaMinimo":
			e.ConsumoEnergiaMinimo, err = decodeOptionalNumberToken(val, key)
		case "consumoEnergiaMaximo":
			e.ConsumoEnergiaMaximo, err = decodeOptionalNumberToken(val, key)
		case "energiaVerde":
			e.EnergiaVerde, err = decodeOptionalBoolField(val, key)
		case "tipoPlanElectricidad":
			e.TipoPlanElectricidad, err = decodeOptionalStringField(val, key)
		case "permanenciaElec":
			e.PermanenciaElec, err = decodeOptionalBoolField(val, key)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func decodeRawPublicOfferGas(raw json.RawMessage) (*rawPublicOfferGas, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	var g rawPublicOfferGas
	err := decodeExactObject(raw, publicOfferGasKnownKeys, func(key string, val json.RawMessage) error {
		var err error
		switch key {
		case "consumoGasMinimo":
			g.ConsumoGasMinimo, err = decodeOptionalNumberToken(val, key)
		case "consumoGasMaximo":
			g.ConsumoGasMaximo, err = decodeOptionalNumberToken(val, key)
		case "tipoPlanGas":
			g.TipoPlanGas, err = decodeOptionalStringField(val, key)
		case "permanenciaGas":
			g.PermanenciaGas, err = decodeOptionalBoolField(val, key)
		case "permanenciaGasMax":
			g.PermanenciaGasMax, err = decodeOptionalNumberToken(val, key)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &g, nil
}

func decodeRawPublicOffer(raw json.RawMessage) (rawPublicOffer, error) {
	var r rawPublicOffer
	err := decodeExactObject(raw, publicOfferKnownKeys, func(key string, val json.RawMessage) error {
		var err error
		switch key {
		case "nombreEmpresa":
			r.NombreEmpresa, err = decodeOptionalStringField(val, key)
		case "nombreMarca":
			r.NombreMarca, err = decodeOptionalStringField(val, key)
		case "nombreOferta":
			r.NombreOferta, err = decodeOptionalStringField(val, key)
		case "tipoOferta":
			r.TipoOferta, err = decodeOptionalStringField(val, key)
		case "estado":
			r.Estado, err = decodeOptionalStringField(val, key)
		case "territorio":
			r.Territorio, err = decodeOptionalStringField(val, key)
		case "fechaDesde":
			r.FechaDesde, err = decodeOptionalStringField(val, key)
		case "fechaHasta":
			r.FechaHasta, err = decodeOptionalStringField(val, key)
		case "descripcion":
			r.Descripcion, err = decodeOptionalStringField(val, key)
		case "infoRevision":
			r.InfoRevision, err = decodeOptionalStringField(val, key)
		case "webOferta":
			r.WebOferta, err = decodeOptionalStringField(val, key)
		case "webContrato":
			r.WebContrato, err = decodeOptionalStringField(val, key)
		case "serviciosObligatorios":
			r.ServiciosObligatorios, err = decodeOptionalBoolField(val, key)
		case "limitada":
			r.Limitada, err = decodeOptionalStringField(val, key)
		case "periodos":
			r.PeriodCount, err = countJSONArrayElements(val, key)
		case "electricidad":
			r.Electricidad, err = decodeRawPublicOfferElec(val)
		case "gas":
			r.Gas, err = decodeRawPublicOfferGas(val)
		}
		return err
	})
	return r, err
}

func decodePublicOffers(ctx context.Context, body []byte) ([]PublicOffer, int, int, bool, []string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, false, nil, err
		}
	}
	if len(body) == 0 || body[0] != '[' {
		return nil, 0, 0, false, nil, &UpstreamError{Message: "CNMC offers endpoint did not return a JSON array"}
	}
	if err := validateUpstreamJSONWithLimits(ctx, body, streamLimits{
		maxRootArray:     maxCatalogOfferRows,
		maxNestedArray:   maxNestedArrayElements,
		maxTotalElements: maxTotalElements,
	}); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, 0, false, nil, err
		}
		return nil, 0, 0, false, nil, &UpstreamError{Message: boundedErrorText("CNMC offers endpoint returned invalid JSON: " + err.Error())}
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(body, &rawItems); err != nil {
		return nil, 0, 0, false, nil, &UpstreamError{Message: "CNMC offers endpoint returned invalid JSON array"}
	}
	if len(rawItems) > maxCatalogOfferRows {
		return nil, 0, 0, false, nil, &UpstreamError{Message: fmt.Sprintf("CNMC offers response exceeded %d-row safety limit", maxCatalogOfferRows)}
	}

	offers := make([]PublicOffer, 0, len(rawItems))
	unusable := 0
	sawNullCompany := false

	for idx, itemRaw := range rawItems {
		if ctx != nil && idx&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, 0, false, nil, err
			}
		}
		r, err := decodeRawPublicOffer(itemRaw)
		if err != nil {
			return nil, 0, 0, false, nil, &UpstreamError{Message: boundedErrorText("CNMC offers endpoint returned invalid JSON: " + err.Error())}
		}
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
			PeriodCount:        r.PeriodCount,
			ElectricityDetails: elecDetails,
			GasDetails:         gasDetails,
		})
	}

	if len(rawItems) > 0 && len(offers) == 0 {
		return nil, len(rawItems), unusable, false, nil, &UpstreamError{Message: fmt.Sprintf("CNMC offers response contained %d unusable offer rows", unusable)}
	}
	var warnings []string
	if unusable > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d unusable upstream offer rows", unusable))
	}
	return offers, len(rawItems), unusable, sawNullCompany, warnings, nil
}

type rawRegulatoryParam struct {
	Grupo       *string
	Nombre      *string
	Valor       *string
	FechaInicio *string
	FechaFin    *string
}

func decodeRawRegulatoryParam(raw json.RawMessage) (rawRegulatoryParam, error) {
	var r rawRegulatoryParam
	err := decodeExactObject(raw, regulatoryParamKnownKeys, func(key string, val json.RawMessage) error {
		var err error
		switch key {
		case "grupo":
			r.Grupo, err = decodeOptionalStringField(val, key)
		case "nombre":
			r.Nombre, err = decodeOptionalStringField(val, key)
		case "valor":
			r.Valor, err = decodeOptionalStringField(val, key)
		case "fechaInicio":
			r.FechaInicio, err = decodeOptionalStringField(val, key)
		case "fechaFin":
			r.FechaFin, err = decodeOptionalStringField(val, key)
		}
		return err
	})
	return r, err
}

func decodeRegulatoryParams(ctx context.Context, body []byte) ([]RegulatoryParam, int, int, []string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, nil, err
		}
	}
	if len(body) == 0 || body[0] != '[' {
		return nil, 0, 0, nil, &UpstreamError{Message: "CNMC parameters endpoint did not return a JSON array"}
	}
	if err := validateUpstreamJSONWithLimits(ctx, body, streamLimits{
		maxRootArray:     maxParamRows,
		maxNestedArray:   maxNestedArrayElements,
		maxTotalElements: maxTotalElements,
	}); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, 0, nil, err
		}
		return nil, 0, 0, nil, &UpstreamError{Message: boundedErrorText("CNMC parameters endpoint returned invalid JSON: " + err.Error())}
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(body, &rawItems); err != nil {
		return nil, 0, 0, nil, &UpstreamError{Message: "CNMC parameters endpoint returned invalid JSON array"}
	}
	if len(rawItems) > maxParamRows {
		return nil, 0, 0, nil, &UpstreamError{Message: fmt.Sprintf("CNMC parameters response exceeded %d-row safety limit", maxParamRows)}
	}

	params := make([]RegulatoryParam, 0, len(rawItems))
	unusable := 0
	for idx, itemRaw := range rawItems {
		if ctx != nil && idx&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, 0, nil, err
			}
		}
		r, err := decodeRawRegulatoryParam(itemRaw)
		if err != nil {
			return nil, 0, 0, nil, &UpstreamError{Message: boundedErrorText("CNMC parameters endpoint returned invalid JSON: " + err.Error())}
		}
		name := trimStringPtr(r.Nombre)
		if name == "" {
			unusable++
			continue
		}
		// M14: Preserve original nullable upstream string verbatim in ValueRaw; trim only parser input.
		var valNum *float64
		if r.Valor != nil {
			valNum, _ = ParseSpanishFloat(*r.Valor)
		}
		params = append(params, RegulatoryParam{
			Group:        trimStringPtr(r.Grupo),
			Name:         name,
			ValueRaw:     r.Valor,
			ValueNumeric: valNum,
			StartDate:    trimStringPtr(r.FechaInicio),
			EndDate:      trimStringPtr(r.FechaFin),
		})
	}
	if len(rawItems) > 0 && len(params) == 0 {
		return nil, len(rawItems), unusable, nil, &UpstreamError{Message: fmt.Sprintf("CNMC parameters response contained %d unusable rows", unusable)}
	}
	var warnings []string
	if unusable > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d unusable upstream parameter rows", unusable))
	}
	return params, len(rawItems), unusable, warnings, nil
}

// decodePVPCDate parses /publico/preciosPVPC/ultimaFecha which may arrive as plain text
// `2026-12-17` or as a JSON string `"2026-12-17"`, rejecting sentinel/out-of-range years (L09).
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
	if parsed.Year() < MinCalendarYear || parsed.Year() > MaxCalendarYear {
		return "", &UpstreamError{Message: fmt.Sprintf("CNMC PVPC date endpoint returned out-of-range year (%d)", parsed.Year())}
	}
	return candidate, nil
}

type rawProvince struct {
	CP        *string
	Provincia *string
}

func decodeRawProvince(raw json.RawMessage) (rawProvince, error) {
	var r rawProvince
	err := decodeExactObject(raw, provinceKnownKeys, func(key string, val json.RawMessage) error {
		var err error
		switch key {
		case "cp":
			r.CP, err = decodeOptionalStringField(val, key)
		case "provincia":
			r.Provincia, err = decodeOptionalStringField(val, key)
		}
		return err
	})
	return r, err
}

func decodeProvinces(ctx context.Context, body []byte) ([]Province, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(body) == 0 || body[0] != '[' {
		return nil, &UpstreamError{Message: "CNMC provinces endpoint did not return a JSON array"}
	}
	if err := validateUpstreamJSONWithLimits(ctx, body, streamLimits{
		maxRootArray:     maxProvinceRows,
		maxNestedArray:   maxNestedArrayElements,
		maxTotalElements: maxTotalElements,
	}); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &UpstreamError{Message: boundedErrorText("CNMC provinces endpoint returned invalid JSON: " + err.Error())}
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(body, &rawItems); err != nil {
		return nil, &UpstreamError{Message: "CNMC provinces endpoint returned invalid JSON array"}
	}
	if len(rawItems) > maxProvinceRows {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC provinces response exceeded %d-row safety limit", maxProvinceRows)}
	}
	provinces := make([]Province, 0, len(rawItems))
	for idx, itemRaw := range rawItems {
		if ctx != nil && idx&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		r, err := decodeRawProvince(itemRaw)
		if err != nil {
			return nil, &UpstreamError{Message: boundedErrorText("CNMC provinces endpoint returned invalid JSON: " + err.Error())}
		}
		cp := trimStringPtr(r.CP)
		name := trimStringPtr(r.Provincia)
		if cp == "" || name == "" {
			return nil, &UpstreamError{Message: "CNMC provinces endpoint returned row missing cp or provincia"}
		}
		// M09: Strictly validate 5 ASCII digits and valid Spanish province range 01..52 before slicing.
		if len(cp) != 5 || !isAllASCIIDigits(cp) {
			return nil, &UpstreamError{Message: "CNMC provinces endpoint returned malformed postal code"}
		}
		provNum, _ := strconv.Atoi(cp[:2])
		if provNum < 1 || provNum > 52 {
			return nil, &UpstreamError{Message: "CNMC provinces endpoint returned out-of-range province code"}
		}
		provinces = append(provinces, Province{
			PostalCode:       cp,
			PostalCodePrefix: cp[:2],
			Name:             name,
		})
	}
	if len(provinces) == 0 {
		return nil, &UpstreamError{Message: "CNMC provinces endpoint returned an empty list"}
	}
	return provinces, nil
}

type rawProfile struct {
	ID           *json.Number
	NombrePerfil *string
	Descripcion  *string
	ConsumoAnual *json.Number
}

func decodeRawProfile(raw json.RawMessage) (rawProfile, error) {
	var r rawProfile
	err := decodeExactObject(raw, profileKnownKeys, func(key string, val json.RawMessage) error {
		var err error
		switch key {
		case "id":
			r.ID, err = decodeOptionalNumberToken(val, key)
		case "nombrePerfil":
			r.NombrePerfil, err = decodeOptionalStringField(val, key)
		case "descripcion":
			r.Descripcion, err = decodeOptionalStringField(val, key)
		case "consumoAnual":
			r.ConsumoAnual, err = decodeOptionalNumberToken(val, key)
		}
		return err
	})
	return r, err
}

func decodeProfiles(ctx context.Context, body []byte) ([]ConsumptionProfile, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(body) == 0 || body[0] != '[' {
		return nil, &UpstreamError{Message: "CNMC profiles endpoint did not return a JSON array"}
	}
	if err := validateUpstreamJSONWithLimits(ctx, body, streamLimits{
		maxRootArray:     maxProfileRows,
		maxNestedArray:   maxNestedArrayElements,
		maxTotalElements: maxTotalElements,
	}); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &UpstreamError{Message: boundedErrorText("CNMC profiles endpoint returned invalid JSON: " + err.Error())}
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(body, &rawItems); err != nil {
		return nil, &UpstreamError{Message: "CNMC profiles endpoint returned invalid JSON array"}
	}
	if len(rawItems) > maxProfileRows {
		return nil, &UpstreamError{Message: fmt.Sprintf("CNMC profiles response exceeded %d-row safety limit", maxProfileRows)}
	}
	profiles := make([]ConsumptionProfile, 0, len(rawItems))
	for idx, itemRaw := range rawItems {
		if ctx != nil && idx&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		r, err := decodeRawProfile(itemRaw)
		if err != nil {
			return nil, &UpstreamError{Message: boundedErrorText("CNMC profiles endpoint returned invalid JSON: " + err.Error())}
		}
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
