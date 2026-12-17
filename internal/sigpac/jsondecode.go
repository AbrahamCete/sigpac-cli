package sigpac

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

const (
	maxUpstreamJSONDepth = 32
	maxCollections       = 100
	maxDecodedFeatures   = 500
)

type jsonContainerFrame struct {
	kind      byte // '{' or '['
	expectKey bool
	seenKeys  map[string]struct{}
}

// validateUpstreamJSON performs single-pass streaming validation rejecting duplicate keys
// at any nesting depth and enforcing maxUpstreamJSONDepth.
func validateUpstreamJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var stack []jsonContainerFrame
	sawRoot := false

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if !sawRoot || len(stack) != 0 {
				return errors.New("unexpected EOF in upstream JSON")
			}
			return nil
		}
		if err != nil {
			return err
		}

		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				if len(stack) > maxUpstreamJSONDepth {
					return errors.New("upstream JSON nesting depth exceeded")
				}
				sawRoot = true
				stack = append(stack, jsonContainerFrame{
					kind:      '{',
					expectKey: true,
					seenKeys:  make(map[string]struct{}),
				})
			case '[':
				if len(stack) > maxUpstreamJSONDepth {
					return errors.New("upstream JSON nesting depth exceeded")
				}
				sawRoot = true
				stack = append(stack, jsonContainerFrame{kind: '['})
			case '}':
				if len(stack) == 0 || stack[len(stack)-1].kind != '{' {
					return errors.New("mismatched closing brace")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
					stack[len(stack)-1].expectKey = true
				}
			case ']':
				if len(stack) == 0 || stack[len(stack)-1].kind != '[' {
					return errors.New("mismatched closing bracket")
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
					return errors.New("expected string object key")
				}
				if _, dup := top.seenKeys[key]; dup {
					return fmt.Errorf("duplicate JSON key %q", key)
				}
				top.seenKeys[key] = struct{}{}
				top.expectKey = false
			} else {
				top.expectKey = true
			}
		}
	}
}

type rawFeatureCollection struct {
	Type           string          `json:"type"`
	NumberMatched  json.RawMessage `json:"numberMatched"`
	NumberReturned json.RawMessage `json:"numberReturned"`
	TimeStamp      string          `json:"timeStamp"`
	Features       json.RawMessage `json:"features"`
}

type rawFeature struct {
	Type       string                     `json:"type"`
	ID         json.RawMessage            `json:"id"`
	Geometry   json.RawMessage            `json:"geometry"`
	Properties map[string]json.RawMessage `json:"properties"`
}

type decodedFeatureCollection struct {
	NumberMatched  *int
	NumberReturned *int
	TimeStamp      string
	Features       []rawFeature
}

func decodeOptionalNonNegInt(raw json.RawMessage, fieldName string) (*int, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	v, err := ParseExactJSONInt64(trimmed)
	if err != nil {
		return nil, fmt.Errorf("field %q must be a non-negative integer", fieldName)
	}
	if v < 0 || v > math.MaxInt {
		return nil, fmt.Errorf("field %q out of non-negative integer range", fieldName)
	}
	iv := int(v)
	return &iv, nil
}

func decodeFeatureCollection(body []byte) (*decodedFeatureCollection, error) {
	if err := validateUpstreamJSON(body); err != nil {
		return nil, &UpstreamError{Message: "SIGPAC response failed JSON validation: " + err.Error()}
	}
	if len(body) == 0 || body[0] != '{' {
		return nil, &UpstreamError{Message: "SIGPAC items response was not a JSON object"}
	}
	var fc rawFeatureCollection
	if err := json.Unmarshal(body, &fc); err != nil {
		return nil, &UpstreamError{Message: "SIGPAC items response had invalid GeoJSON structure"}
	}
	if fc.Type != "FeatureCollection" {
		return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC items response had unexpected GeoJSON type %q (expected FeatureCollection)", fc.Type)}
	}

	matched, err := decodeOptionalNonNegInt(fc.NumberMatched, "numberMatched")
	if err != nil {
		return nil, &UpstreamError{Message: "SIGPAC items response: " + err.Error()}
	}
	returned, err := decodeOptionalNonNegInt(fc.NumberReturned, "numberReturned")
	if err != nil {
		return nil, &UpstreamError{Message: "SIGPAC items response: " + err.Error()}
	}

	featRaw := trimJSONWhitespace(fc.Features)
	if len(featRaw) == 0 || featRaw[0] != '[' {
		return nil, &UpstreamError{Message: "SIGPAC items response missing required features array"}
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(featRaw, &rawItems); err != nil {
		return nil, &UpstreamError{Message: "SIGPAC items response had invalid features array"}
	}
	if len(rawItems) > maxDecodedFeatures {
		return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC items response exceeded %d-feature safety limit", maxDecodedFeatures)}
	}

	features := make([]rawFeature, 0, len(rawItems))
	for i, item := range rawItems {
		ti := trimJSONWhitespace(item)
		if len(ti) == 0 || ti[0] != '{' {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC feature[%d] is not a JSON object", i)}
		}
		var f rawFeature
		if err := json.Unmarshal(ti, &f); err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC feature[%d] had invalid JSON structure", i)}
		}
		if f.Type != "Feature" {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC feature[%d] had unexpected type %q (expected Feature)", i, f.Type)}
		}
		features = append(features, f)
	}

	return &decodedFeatureCollection{
		NumberMatched:  matched,
		NumberReturned: returned,
		TimeStamp:      strings.TrimSpace(fc.TimeStamp),
		Features:       features,
	}, nil
}

func decodeCollections(body []byte) (*CollectionsResult, error) {
	if err := validateUpstreamJSON(body); err != nil {
		return nil, &UpstreamError{Message: "SIGPAC collections response failed JSON validation: " + err.Error()}
	}
	if len(body) == 0 || body[0] != '{' {
		return nil, &UpstreamError{Message: "SIGPAC collections response was not a JSON object"}
	}

	var raw struct {
		Collections json.RawMessage `json:"collections"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &UpstreamError{Message: "SIGPAC collections response had invalid structure"}
	}
	trimmedCols := trimJSONWhitespace(raw.Collections)
	if len(trimmedCols) == 0 || trimmedCols[0] != '[' {
		return nil, &UpstreamError{Message: "SIGPAC collections response missing required collections array"}
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmedCols, &rawItems); err != nil {
		return nil, &UpstreamError{Message: "SIGPAC collections response had invalid collections array"}
	}
	if len(rawItems) > maxCollections {
		return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collections response exceeded %d-collection safety limit", maxCollections)}
	}

	cols := make([]CollectionSummary, 0, len(rawItems))
	for i, item := range rawItems {
		ti := trimJSONWhitespace(item)
		if len(ti) == 0 || ti[0] != '{' {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] is not a JSON object", i)}
		}
		var c struct {
			ID          string   `json:"id"`
			Title       string   `json:"title"`
			Description string   `json:"description"`
			Keywords    []string `json:"keywords"`
			Extent      *struct {
				Spatial *struct {
					BBox [][]float64 `json:"bbox"`
					CRS  string      `json:"crs"`
				} `json:"spatial"`
				Temporal *struct {
					Interval [][]*string `json:"interval"`
				} `json:"temporal"`
			} `json:"extent"`
		}
		if err := json.Unmarshal(ti, &c); err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] had invalid JSON structure", i)}
		}
		id := strings.TrimSpace(c.ID)
		if id == "" {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] missing required id", i)}
		}
		summary := CollectionSummary{
			ID:          id,
			Title:       strings.TrimSpace(c.Title),
			Description: strings.TrimSpace(c.Description),
			Keywords:    c.Keywords,
		}
		if c.Extent != nil {
			if c.Extent.Spatial != nil {
				summary.SpatialCRS = strings.TrimSpace(c.Extent.Spatial.CRS)
				for _, bb := range c.Extent.Spatial.BBox {
					if len(bb) >= 4 {
						summary.SpatialBBox = append(summary.SpatialBBox, [4]float64{bb[0], bb[1], bb[2], bb[3]})
					}
				}
			}
			if c.Extent.Temporal != nil {
				for _, iv := range c.Extent.Temporal.Interval {
					if len(iv) >= 2 {
						var start, end string
						if iv[0] != nil {
							start = strings.TrimSpace(*iv[0])
						}
						if iv[1] != nil {
							end = strings.TrimSpace(*iv[1])
						}
						summary.TemporalInterval = append(summary.TemporalInterval, [2]string{start, end})
					}
				}
			}
		}
		cols = append(cols, summary)
	}

	return &CollectionsResult{
		Count:       len(cols),
		Collections: cols,
		Attribution: Attribution,
		License:     LicenseName,
		LicenseURL:  LicenseURL,
	}, nil
}

func decodeFeatureID(raw json.RawMessage) string {
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return ""
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	if v, err := ParseExactJSONInt64(t); err == nil {
		return strconv.FormatInt(v, 10)
	}
	return ""
}

func propInt(props map[string]json.RawMessage, key string, warnings *[]string) *int {
	raw, ok := props[key]
	if !ok {
		return nil
	}
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	v, err := ParseExactJSONInt64(t)
	if err != nil || v < math.MinInt || v > math.MaxInt {
		*warnings = append(*warnings, fmt.Sprintf("property %q had unparseable integer value", key))
		return nil
	}
	iv := int(v)
	return &iv
}

func propInt64(props map[string]json.RawMessage, key string, warnings *[]string) *int64 {
	raw, ok := props[key]
	if !ok {
		return nil
	}
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	v, err := ParseExactJSONInt64(t)
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("property %q had unparseable int64 value", key))
		return nil
	}
	return &v
}

func propFloat(props map[string]json.RawMessage, key string, warnings *[]string) *float64 {
	raw, ok := props[key]
	if !ok {
		return nil
	}
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	v, err := ParseExactJSONFloat64(t)
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("property %q had unparseable numeric value", key))
		return nil
	}
	return &v
}

func propString(props map[string]json.RawMessage, key string, warnings *[]string) string {
	raw, ok := props[key]
	if !ok {
		return ""
	}
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return ""
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			*warnings = append(*warnings, fmt.Sprintf("property %q had invalid string value", key))
			return ""
		}
		return strings.TrimSpace(s)
	}
	// Some upstream fields may serialize scalar codes as numbers; preserve honestly without coercing objects/arrays.
	if v, err := ParseExactJSONInt64(t); err == nil {
		return strconv.FormatInt(v, 10)
	}
	*warnings = append(*warnings, fmt.Sprintf("property %q had unexpected non-string type", key))
	return ""
}

func normalizeParcelFeature(f rawFeature, includeGeom bool) ParcelFeature {
	var warnings []string
	props := f.Properties
	if props == nil {
		warnings = append(warnings, "feature properties object was null or missing")
		props = map[string]json.RawMessage{}
	}

	prov := propInt(props, "provincia", &warnings)
	mun := propInt(props, "municipio", &warnings)
	agr := propInt(props, "agregado", &warnings)
	zona := propInt(props, "zona", &warnings)
	pol := propInt(props, "poligono", &warnings)
	parc := propInt(props, "parcela", &warnings)
	rec := propInt(props, "recinto", &warnings)

	geom, gerr := SummarizeGeometry(f.Geometry, includeGeom)
	if gerr != nil {
		warnings = append(warnings, "geometry omitted: "+gerr.Error())
	}

	return ParcelFeature{
		ID:             decodeFeatureID(f.ID),
		DNPK:           propInt64(props, "dn_pk", &warnings),
		Provincia:      prov,
		Municipio:      mun,
		Agregado:       agr,
		Zona:           zona,
		Poligono:       pol,
		Parcela:        parc,
		Recinto:        rec,
		SIGPACRef:      formatSIGPACRef(prov, mun, agr, zona, pol, parc, rec),
		UsoSIGPAC:      propString(props, "uso_sigpac", &warnings),
		DNSurface:      propFloat(props, "dn_surface", &warnings),
		PendienteMedia: propFloat(props, "pendiente_media", &warnings),
		Altitud:        propFloat(props, "altitud", &warnings),
		CoefRegadio:    propFloat(props, "coef_regadio", &warnings),
		Admisibilidad:  propFloat(props, "admisibilidad", &warnings),
		Incidencias:    propString(props, "incidencias", &warnings),
		Geometry:       geom,
		Warnings:       warnings,
	}
}

func normalizeCropFeature(f rawFeature, includeGeom bool) CropFeature {
	var warnings []string
	props := f.Properties
	if props == nil {
		warnings = append(warnings, "feature properties object was null or missing")
		props = map[string]json.RawMessage{}
	}

	prov := propInt(props, "provincia", &warnings)
	mun := propInt(props, "municipio", &warnings)
	agr := propInt(props, "agregado", &warnings)
	zona := propInt(props, "zona", &warnings)
	pol := propInt(props, "poligono", &warnings)
	parc := propInt(props, "parcela", &warnings)
	rec := propInt(props, "recinto", &warnings)

	geom, gerr := SummarizeGeometry(f.Geometry, includeGeom)
	if gerr != nil {
		warnings = append(warnings, "geometry omitted: "+gerr.Error())
	}

	return CropFeature{
		ID:                decodeFeatureID(f.ID),
		DNPK:              propInt64(props, "dn_pk", &warnings),
		DNOID:             propInt64(props, "dn_oid", &warnings),
		LDRecinto:         propInt64(props, "ld_recinto", &warnings),
		Provincia:         prov,
		Municipio:         mun,
		Agregado:          agr,
		Zona:              zona,
		Poligono:          pol,
		Parcela:           parc,
		Recinto:           rec,
		SIGPACRef:         formatSIGPACRef(prov, mun, agr, zona, pol, parc, rec),
		ExpAno:            propInt(props, "exp_ano", &warnings),
		ExpCA:             propInt(props, "exp_ca", &warnings),
		ExpProvincia:      propInt(props, "exp_provincia", &warnings),
		ExpNum:            propString(props, "exp_num", &warnings),
		ParcProducto:      propInt(props, "parc_producto", &warnings),
		ParcSistExp:       propString(props, "parc_sistexp", &warnings),
		ParcSupCult:       propInt64(props, "parc_supcult", &warnings),
		ParcSIE:           propString(props, "parc_sie", &warnings),
		ParcAyudaSol:      propString(props, "parc_ayudasol", &warnings),
		PDRRec:            propString(props, "pdr_rec", &warnings),
		CultSecunProducto: propInt(props, "cultsecun_producto", &warnings),
		CultSecunAyudaSol: propString(props, "cultsecun_ayudasol", &warnings),
		ParcIndCultApro:   propInt(props, "parc_indcultapro", &warnings),
		TipoAprovecha:     propString(props, "tipo_aprovecha", &warnings),
		DNSurface:         propFloat(props, "dn_surface", &warnings),
		DNPerimeter:       propFloat(props, "dn_perimeter", &warnings),
		Geometry:          geom,
		Warnings:          warnings,
	}
}

func normalizeLandscapeFeature(layer string, f rawFeature, includeGeom bool) LandscapeFeature {
	var warnings []string
	props := f.Properties
	if props == nil {
		warnings = append(warnings, "feature properties object was null or missing")
		props = map[string]json.RawMessage{}
	}

	geom, gerr := SummarizeGeometry(f.Geometry, includeGeom)
	if gerr != nil {
		warnings = append(warnings, "geometry omitted: "+gerr.Error())
	}

	return LandscapeFeature{
		Layer:        layer,
		Kind:         landscapeKindForLayer(layer),
		ID:           decodeFeatureID(f.ID),
		DNPK:         propInt64(props, "dn_pk", &warnings),
		DNOID:        propInt64(props, "dn_oid", &warnings),
		Provincia:    propInt(props, "provincia", &warnings),
		Municipio:    propInt(props, "municipio", &warnings),
		TipoElemento: propString(props, "tipo_elemento", &warnings),
		DNSurface:    propFloat(props, "dn_surface", &warnings),
		DNPerimeter:  propFloat(props, "dn_perimeter", &warnings),
		MotivoCambio: propInt(props, "motivo_cambio", &warnings),
		Situacion:    propInt(props, "situacion", &warnings),
		Geometry:     geom,
		Warnings:     warnings,
	}
}

func checkTruncation(layer string, matched, returned *int, featureCount int) (bool, string) {
	if matched == nil {
		return false, ""
	}
	shown := featureCount
	if returned != nil && *returned < shown {
		shown = *returned
	}
	if *matched > shown {
		return true, fmt.Sprintf("results truncated on %s: showing %d of %d matched features (increase --limit up to %d, paginate with --offset, or narrow the bounding box)", layer, shown, *matched, MaxLimit)
	}
	return false, ""
}
