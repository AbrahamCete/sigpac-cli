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
	maxUpstreamJSONDepth  = 32
	maxCollections        = 100
	maxDecodedFeatures    = 500
	maxCollectionLinks    = 100
	maxCollectionKeywords = 256
	maxExtentBBoxes       = 64
	maxTemporalIntervals  = 64
)

var (
	errArrayLimitExceeded = errors.New("JSON array exceeded maximum allowed element count")

	fcKnownKeys = map[string]bool{
		"type":           true,
		"numberMatched":  true,
		"numberReturned": true,
		"timeStamp":      true,
		"features":       true,
		"links":          true,
	}
	featureKnownKeys = map[string]bool{
		"type":       true,
		"id":         true,
		"geometry":   true,
		"properties": true,
	}
	linkKnownKeys = map[string]bool{
		"rel":  true,
		"href": true,
	}
	collectionsRootKnownKeys = map[string]bool{
		"collections": true,
	}
	collectionKnownKeys = map[string]bool{
		"id":          true,
		"title":       true,
		"description": true,
		"keywords":    true,
		"extent":      true,
	}
	extentKnownKeys = map[string]bool{
		"spatial":  true,
		"temporal": true,
	}
	spatialExtentKnownKeys = map[string]bool{
		"bbox": true,
		"crs":  true,
	}
	temporalExtentKnownKeys = map[string]bool{
		"interval": true,
	}
)

type jsonContainerFrame struct {
	kind      byte // '{' or '['
	expectKey bool
	seenKeys  map[string]struct{}
}

// validateUpstreamJSON performs single-pass streaming validation rejecting duplicate keys
// at any nesting depth and enforcing maxUpstreamJSONDepth simultaneous open containers.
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
			return errors.New("malformed upstream JSON token")
		}

		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				if len(stack) >= maxUpstreamJSONDepth {
					return errors.New("upstream JSON nesting depth exceeded")
				}
				sawRoot = true
				stack = append(stack, jsonContainerFrame{
					kind:      '{',
					expectKey: true,
					seenKeys:  make(map[string]struct{}),
				})
			case '[':
				if len(stack) >= maxUpstreamJSONDepth {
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
				return errors.New("unexpected JSON delimiter")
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
					return fmt.Errorf("duplicate JSON object key at depth %d", len(stack))
				}
				top.seenKeys[key] = struct{}{}
				top.expectKey = false
			} else {
				top.expectKey = true
			}
		}
	}
}

// decodeExactObject decodes a JSON object with exact case-sensitive keys, rejecting duplicate
// keys and case-variant aliases of any known schema key without reflecting untrusted keys.
func decodeExactObject(raw []byte, knownKeys map[string]bool) (map[string]json.RawMessage, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("expected JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("invalid JSON object")
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("expected JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, errors.New("invalid JSON object key")
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected string object key")
		}
		if _, dup := fields[key]; dup {
			return nil, errors.New("duplicate JSON object key")
		}
		if knownKeys != nil && !knownKeys[key] {
			for canonical := range knownKeys {
				if strings.EqualFold(key, canonical) {
					return nil, fmt.Errorf("ambiguous case-variant alias for canonical field %q", canonical)
				}
			}
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, errors.New("invalid JSON object value")
		}
		fields[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, errors.New("unterminated JSON object")
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, errors.New("unterminated JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing tokens after JSON object")
	}
	return fields, nil
}

// decodeBoundedArray streams a JSON array and stops before allocating/decoding element maxItems+1.
func decodeBoundedArray(raw []byte, maxItems int) ([]json.RawMessage, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("expected JSON array")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("invalid JSON array")
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("expected JSON array")
	}
	items := make([]json.RawMessage, 0)
	for dec.More() {
		if len(items) >= maxItems {
			return nil, errArrayLimitExceeded
		}
		var elem json.RawMessage
		if err := dec.Decode(&elem); err != nil {
			return nil, errors.New("invalid JSON array element")
		}
		items = append(items, elem)
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, errors.New("unterminated JSON array")
	}
	if d, ok := endTok.(json.Delim); !ok || d != ']' {
		return nil, errors.New("unterminated JSON array")
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing tokens after JSON array")
	}
	return items, nil
}

func decodeStrictJSONString(raw json.RawMessage) (string, error) {
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || t[0] != '"' {
		return "", errors.New("expected JSON string")
	}
	var s string
	if err := json.Unmarshal(t, &s); err != nil {
		return "", errors.New("invalid JSON string")
	}
	return s, nil
}

func decodeOptionalJSONString(raw json.RawMessage, present bool, fieldName string) (string, error) {
	if !present {
		return "", nil
	}
	t := trimJSONWhitespace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return "", nil
	}
	s, err := decodeStrictJSONString(t)
	if err != nil {
		return "", fmt.Errorf("field %q must be a string", fieldName)
	}
	return s, nil
}

type rawFeature struct {
	Type       string
	ID         json.RawMessage
	Geometry   json.RawMessage
	Properties map[string]json.RawMessage
}

type decodedFeatureCollection struct {
	NumberMatched  *int
	NumberReturned *int
	TimeStamp      string
	HasNextLink    bool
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

func detectNextLink(rawLinks json.RawMessage) (bool, error) {
	trimmed := trimJSONWhitespace(rawLinks)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false, nil
	}
	if trimmed[0] != '[' {
		return false, errors.New("links must be a JSON array")
	}
	items, err := decodeBoundedArray(trimmed, maxCollectionLinks)
	if err != nil {
		if errors.Is(err, errArrayLimitExceeded) {
			return false, fmt.Errorf("links array exceeded %d-entry safety limit", maxCollectionLinks)
		}
		return false, err
	}
	for _, item := range items {
		ti := trimJSONWhitespace(item)
		if len(ti) == 0 || ti[0] != '{' {
			continue
		}
		fields, err := decodeExactObject(ti, linkKnownKeys)
		if err != nil {
			return false, err
		}
		if rawRel, ok := fields["rel"]; ok {
			if rel, err := decodeStrictJSONString(rawRel); err == nil && strings.EqualFold(strings.TrimSpace(rel), "next") {
				return true, nil
			}
		}
	}
	return false, nil
}

func decodeFeatureCollection(body []byte) (*decodedFeatureCollection, error) {
	if err := validateUpstreamJSON(body); err != nil {
		return nil, &UpstreamError{Message: "SIGPAC response failed JSON validation: " + err.Error()}
	}
	if len(body) == 0 || body[0] != '{' {
		return nil, &UpstreamError{Message: "SIGPAC items response was not a JSON object"}
	}
	top, err := decodeExactObject(body, fcKnownKeys)
	if err != nil {
		return nil, &UpstreamError{Message: "SIGPAC items response had invalid GeoJSON structure: " + err.Error()}
	}

	rawType, okType := top["type"]
	if !okType {
		return nil, &UpstreamError{Message: "SIGPAC items response missing required GeoJSON type"}
	}
	fcType, err := decodeStrictJSONString(rawType)
	if err != nil || fcType != "FeatureCollection" {
		return nil, &UpstreamError{Message: "SIGPAC items response had unexpected GeoJSON type (expected FeatureCollection)"}
	}

	matched, err := decodeOptionalNonNegInt(top["numberMatched"], "numberMatched")
	if err != nil {
		return nil, &UpstreamError{Message: "SIGPAC items response: " + err.Error()}
	}
	returned, err := decodeOptionalNonNegInt(top["numberReturned"], "numberReturned")
	if err != nil {
		return nil, &UpstreamError{Message: "SIGPAC items response: " + err.Error()}
	}
	tsRaw, hasTS := top["timeStamp"]
	ts, err := decodeOptionalJSONString(tsRaw, hasTS, "timeStamp")
	if err != nil {
		return nil, &UpstreamError{Message: "SIGPAC items response: " + err.Error()}
	}
	hasNext, err := detectNextLink(top["links"])
	if err != nil {
		return nil, &UpstreamError{Message: "SIGPAC items response links invalid: " + err.Error()}
	}

	featRaw := trimJSONWhitespace(top["features"])
	if len(featRaw) == 0 || featRaw[0] != '[' {
		return nil, &UpstreamError{Message: "SIGPAC items response missing required features array"}
	}

	rawItems, err := decodeBoundedArray(featRaw, maxDecodedFeatures)
	if err != nil {
		if errors.Is(err, errArrayLimitExceeded) {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC items response exceeded %d-feature safety limit", maxDecodedFeatures)}
		}
		return nil, &UpstreamError{Message: "SIGPAC items response had invalid features array"}
	}

	features := make([]rawFeature, 0, len(rawItems))
	for i, item := range rawItems {
		ti := trimJSONWhitespace(item)
		if len(ti) == 0 || ti[0] != '{' {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC feature[%d] is not a JSON object", i)}
		}
		ff, err := decodeExactObject(ti, featureKnownKeys)
		if err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC feature[%d] had invalid JSON structure: %s", i, err.Error())}
		}
		ftRaw, okFT := ff["type"]
		if !okFT {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC feature[%d] missing required type", i)}
		}
		ft, err := decodeStrictJSONString(ftRaw)
		if err != nil || ft != "Feature" {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC feature[%d] had unexpected type (expected Feature)", i)}
		}
		var props map[string]json.RawMessage
		if rawProps, okP := ff["properties"]; okP {
			tp := trimJSONWhitespace(rawProps)
			if len(tp) > 0 && !bytes.Equal(tp, []byte("null")) {
				props, err = decodeExactObject(tp, nil)
				if err != nil {
					return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC feature[%d] properties was not a valid JSON object", i)}
				}
			}
		}
		features = append(features, rawFeature{
			Type:       ft,
			ID:         ff["id"],
			Geometry:   ff["geometry"],
			Properties: props,
		})
	}

	return &decodedFeatureCollection{
		NumberMatched:  matched,
		NumberReturned: returned,
		TimeStamp:      strings.TrimSpace(ts),
		HasNextLink:    hasNext,
		Features:       features,
	}, nil
}

// validateFeatureCollectionCounts enforces OGC API Features count coherence per layer:
// features length cannot exceed requested limit, numberReturned (when present) must equal
// features length, and numberMatched (when present) must be consistent with returned count
// and pagination offset.
func validateFeatureCollectionCounts(fc *decodedFeatureCollection, layer string, limit, offset int) error {
	n := len(fc.Features)
	if limit > 0 && n > limit {
		return &UpstreamError{Message: fmt.Sprintf("SIGPAC %s response returned %d features exceeding requested limit %d", layer, n, limit)}
	}
	if fc.NumberReturned != nil && *fc.NumberReturned != n {
		return &UpstreamError{Message: fmt.Sprintf("SIGPAC %s response numberReturned (%d) does not match features array length (%d)", layer, *fc.NumberReturned, n)}
	}
	if fc.NumberMatched != nil {
		matched := *fc.NumberMatched
		if matched < n {
			return &UpstreamError{Message: fmt.Sprintf("SIGPAC %s response numberMatched (%d) is smaller than returned feature count (%d)", layer, matched, n)}
		}
		if offset == 0 && limit > 0 && n == 0 && matched > 0 {
			return &UpstreamError{Message: fmt.Sprintf("SIGPAC %s response reported numberMatched=%d with an empty first page", layer, matched)}
		}
		if offset > 0 && n > 0 && matched-n < offset {
			return &UpstreamError{Message: fmt.Sprintf("SIGPAC %s response numberMatched (%d) is smaller than offset (%d) + returned features (%d)", layer, matched, offset, n)}
		}
	}
	return nil
}

func decodeCollections(body []byte) (*CollectionsResult, error) {
	if err := validateUpstreamJSON(body); err != nil {
		return nil, &UpstreamError{Message: "SIGPAC collections response failed JSON validation: " + err.Error()}
	}
	if len(body) == 0 || body[0] != '{' {
		return nil, &UpstreamError{Message: "SIGPAC collections response was not a JSON object"}
	}

	top, err := decodeExactObject(body, collectionsRootKnownKeys)
	if err != nil {
		return nil, &UpstreamError{Message: "SIGPAC collections response had invalid structure: " + err.Error()}
	}
	trimmedCols := trimJSONWhitespace(top["collections"])
	if len(trimmedCols) == 0 || trimmedCols[0] != '[' {
		return nil, &UpstreamError{Message: "SIGPAC collections response missing required collections array"}
	}

	rawItems, err := decodeBoundedArray(trimmedCols, maxCollections)
	if err != nil {
		if errors.Is(err, errArrayLimitExceeded) {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collections response exceeded %d-collection safety limit", maxCollections)}
		}
		return nil, &UpstreamError{Message: "SIGPAC collections response had invalid collections array"}
	}

	cols := make([]CollectionSummary, 0, len(rawItems))
	for i, item := range rawItems {
		ti := trimJSONWhitespace(item)
		if len(ti) == 0 || ti[0] != '{' {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] is not a JSON object", i)}
		}
		cf, err := decodeExactObject(ti, collectionKnownKeys)
		if err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] had invalid JSON structure: %s", i, err.Error())}
		}
		rawID, okID := cf["id"]
		if !okID {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] missing required id", i)}
		}
		idVal, err := decodeStrictJSONString(rawID)
		if err != nil || strings.TrimSpace(idVal) == "" {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] missing required id", i)}
		}
		title, err := decodeOptionalJSONString(cf["title"], cf["title"] != nil, "title")
		if err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d]: %s", i, err.Error())}
		}
		desc, err := decodeOptionalJSONString(cf["description"], cf["description"] != nil, "description")
		if err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d]: %s", i, err.Error())}
		}

		var keywords []string
		if rawKW, okKW := cf["keywords"]; okKW {
			tkw := trimJSONWhitespace(rawKW)
			if len(tkw) > 0 && !bytes.Equal(tkw, []byte("null")) {
				kwItems, err := decodeBoundedArray(tkw, maxCollectionKeywords)
				if err != nil {
					return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] had invalid keywords array", i)}
				}
				for _, kwi := range kwItems {
					ks, err := decodeStrictJSONString(kwi)
					if err != nil {
						return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] keyword must be a string", i)}
					}
					keywords = append(keywords, ks)
				}
			}
		}

		summary := CollectionSummary{
			ID:          strings.TrimSpace(idVal),
			Title:       strings.TrimSpace(title),
			Description: strings.TrimSpace(desc),
			Keywords:    keywords,
		}

		if rawExt, okExt := cf["extent"]; okExt {
			te := trimJSONWhitespace(rawExt)
			if len(te) > 0 && !bytes.Equal(te, []byte("null")) {
				if err := decodeCollectionExtent(te, i, &summary); err != nil {
					return nil, err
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

func decodeCollectionExtent(raw []byte, colIdx int, summary *CollectionSummary) error {
	ef, err := decodeExactObject(raw, extentKnownKeys)
	if err != nil {
		return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] extent invalid: %s", colIdx, err.Error())}
	}
	if rawSpatial, okS := ef["spatial"]; okS {
		ts := trimJSONWhitespace(rawSpatial)
		if len(ts) > 0 && !bytes.Equal(ts, []byte("null")) {
			sf, err := decodeExactObject(ts, spatialExtentKnownKeys)
			if err != nil {
				return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] spatial extent invalid: %s", colIdx, err.Error())}
			}
			crs, err := decodeOptionalJSONString(sf["crs"], sf["crs"] != nil, "crs")
			if err != nil {
				return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] spatial extent: %s", colIdx, err.Error())}
			}
			summary.SpatialCRS = strings.TrimSpace(crs)
			if rawBBoxes, okBB := sf["bbox"]; okBB {
				tbb := trimJSONWhitespace(rawBBoxes)
				if len(tbb) > 0 && !bytes.Equal(tbb, []byte("null")) {
					bbItems, err := decodeBoundedArray(tbb, maxExtentBBoxes)
					if err != nil {
						return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] spatial extent bbox array invalid", colIdx)}
					}
					for _, rawBB := range bbItems {
						ordItems, err := decodeBoundedArray(rawBB, 6)
						if err != nil {
							return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] spatial extent bbox must have 4 or 6 numeric ordinates", colIdx)}
						}
						if len(ordItems) != 4 && len(ordItems) != 6 {
							return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] spatial extent bbox must have 4 or 6 numeric ordinates (got %d)", colIdx, len(ordItems))}
						}
						bbox := make([]float64, len(ordItems))
						for oi, ordRaw := range ordItems {
							to := trimJSONWhitespace(ordRaw)
							if len(to) == 0 || bytes.Equal(to, []byte("null")) {
								return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] spatial extent bbox[%d] must be a number, not null", colIdx, oi)}
							}
							_, v, err := ParseBoundedJSONDecimal(to)
							if err != nil {
								return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] spatial extent bbox[%d] invalid: %s", colIdx, oi, err.Error())}
							}
							bbox[oi] = v
						}
						summary.SpatialBBox = append(summary.SpatialBBox, bbox)
					}
				}
			}
		}
	}
	if rawTemporal, okT := ef["temporal"]; okT {
		tt := trimJSONWhitespace(rawTemporal)
		if len(tt) > 0 && !bytes.Equal(tt, []byte("null")) {
			tf, err := decodeExactObject(tt, temporalExtentKnownKeys)
			if err != nil {
				return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] temporal extent invalid: %s", colIdx, err.Error())}
			}
			if rawIvs, okIv := tf["interval"]; okIv {
				tiv := trimJSONWhitespace(rawIvs)
				if len(tiv) > 0 && !bytes.Equal(tiv, []byte("null")) {
					ivItems, err := decodeBoundedArray(tiv, maxTemporalIntervals)
					if err != nil {
						return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] temporal extent interval array invalid", colIdx)}
					}
					for _, rawIv := range ivItems {
						bounds, err := decodeBoundedArray(rawIv, 2)
						if err != nil || len(bounds) != 2 {
							return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] temporal extent interval must contain exactly 2 endpoints", colIdx)}
						}
						var pair [2]*string
						for bi, bRaw := range bounds {
							tb := trimJSONWhitespace(bRaw)
							if len(tb) == 0 || bytes.Equal(tb, []byte("null")) {
								pair[bi] = nil
								continue
							}
							s, err := decodeStrictJSONString(tb)
							if err != nil {
								return &UpstreamError{Message: fmt.Sprintf("SIGPAC collection[%d] temporal interval endpoint must be string or null", colIdx)}
							}
							tsVal := strings.TrimSpace(s)
							pair[bi] = &tsVal
						}
						summary.TemporalInterval = append(summary.TemporalInterval, pair)
					}
				}
			}
		}
	}
	return nil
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
	} else {
		checkSIGPACGeometryLocation(geom, &warnings)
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
	} else {
		checkSIGPACGeometryLocation(geom, &warnings)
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
	} else {
		checkSIGPACGeometryLocation(geom, &warnings)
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

func checkTruncation(layer string, matched, returned *int, featureCount int, hasNextLink bool) (bool, string) {
	if matched == nil {
		if hasNextLink {
			return true, fmt.Sprintf("results on %s may be truncated: upstream omitted numberMatched but advertised a rel=next continuation link (increase --limit up to %d, paginate with --offset, or narrow the bounding box)", layer, MaxLimit)
		}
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
