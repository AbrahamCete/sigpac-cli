package sigpac

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	metersPerDegreeLat         = 111320.0
	centroidBBoxTolerance      = 1e-12
	maxGeometryVertices        = 250000
	maxGeometryCollectionItems = 1000
	maxGeometryCollectionDepth = 8
	maxPositionOrdinates       = 16
)

var (
	spainMinLatRat = big.NewRat(26, 1)
	spainMaxLatRat = big.NewRat(45, 1)
	spainMinLonRat = big.NewRat(-20, 1)
	spainMaxLonRat = big.NewRat(6, 1)
	wgs84MinLatRat = big.NewRat(-90, 1)
	wgs84MaxLatRat = big.NewRat(90, 1)
	wgs84MinLonRat = big.NewRat(-180, 1)
	wgs84MaxLonRat = big.NewRat(180, 1)
	minRadiusRat   = big.NewRat(1, 1)
	maxRadiusRat   = big.NewRat(1000, 1)
	maxBBoxSpanRat = big.NewRat(5, 100) // 0.05 degrees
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

// ValidateLayer checks whether layer is one of the 5 supported SIGPAC OGC API collections.
func ValidateLayer(layer string) (string, error) {
	if HasInvalidInputText(layer) {
		return "", &ValidationError{Message: "invalid layer: must be valid UTF-8 without control characters"}
	}
	norm := strings.ToLower(strings.TrimSpace(layer))
	switch norm {
	case LayerRecintos, LayerCultivoDeclarado, LayerLandscapeArea, LayerLandscapeLine, LayerLandscapePoint:
		return norm, nil
	default:
		return "", &ValidationError{Message: fmt.Sprintf("invalid layer %q: expected one of %s", layer, strings.Join(ValidLayers, ", "))}
	}
}

// NormalizeLandscapeKind maps a landscape kind token ("area", "linea"/"line", "punto"/"point", "all")
// to its canonical kind and corresponding SIGPAC collection names.
func NormalizeLandscapeKind(raw string) (string, []string, error) {
	if HasInvalidInputText(raw) {
		return "", nil, &ValidationError{Message: "invalid kind: must be valid UTF-8 without control characters"}
	}
	t := strings.ToLower(strings.TrimSpace(raw))
	if t == "" || t == "all" {
		return "all", []string{LayerLandscapeArea, LayerLandscapeLine, LayerLandscapePoint}, nil
	}
	switch t {
	case "area":
		return "area", []string{LayerLandscapeArea}, nil
	case "linea", "line":
		return "linea", []string{LayerLandscapeLine}, nil
	case "punto", "point":
		return "punto", []string{LayerLandscapePoint}, nil
	default:
		return "", nil, &ValidationError{Message: fmt.Sprintf("invalid kind %q: expected area, linea, punto, or all", raw)}
	}
}

func landscapeKindForLayer(layer string) string {
	switch layer {
	case LayerLandscapeArea:
		return "area"
	case LayerLandscapeLine:
		return "linea"
	case LayerLandscapePoint:
		return "punto"
	default:
		return ""
	}
}

// ValidateProvince checks that prov is a valid Spanish INE province code (1..52).
func ValidateProvince(prov int) error {
	if prov < MinProvince || prov > MaxProvince {
		return &ValidationError{Message: fmt.Sprintf("invalid province %d: expected Spanish INE province code between %d and %d", prov, MinProvince, MaxProvince)}
	}
	return nil
}

// ValidateDNPK checks that dn_pk is a strictly positive 64-bit integer.
func ValidateDNPK(dnPK int64) error {
	if dnPK <= 0 {
		return &ValidationError{Message: fmt.Sprintf("invalid dn_pk %d: must be a positive integer", dnPK)}
	}
	return nil
}

// ValidateSpainCoordDecimals validates exact decimal latitude and longitude tokens against
// WGS84 and Spain bounds using exact rational comparisons so values like 45.000000000000001
// cannot round onto an allowed boundary.
func ValidateSpainCoordDecimals(latRaw, lonRaw []byte) (float64, float64, error) {
	latRat, lat, err := ParseBoundedJSONDecimal(bytes.TrimSpace(latRaw))
	if err != nil {
		return 0, 0, &ValidationError{Message: fmt.Sprintf("invalid lat: %s", err.Error())}
	}
	lonRat, lon, err := ParseBoundedJSONDecimal(bytes.TrimSpace(lonRaw))
	if err != nil {
		return 0, 0, &ValidationError{Message: fmt.Sprintf("invalid lon: %s", err.Error())}
	}
	if err := validateSpainCoordsRat(latRat, lonRat, lat, lon); err != nil {
		return 0, 0, err
	}
	return lat, lon, nil
}

// ValidateRadiusDecimal validates an exact decimal radius_m token against [MinRadiusM, MaxRadiusM]
// using exact rational comparisons so values like 1000.000000000000001 cannot round onto the cap.
func ValidateRadiusDecimal(radRaw []byte) (float64, error) {
	radRat, v, err := ParseBoundedJSONDecimal(bytes.TrimSpace(radRaw))
	if err != nil {
		return 0, &ValidationError{Message: fmt.Sprintf("invalid radius_m: %s", err.Error())}
	}
	if radRat.Cmp(minRadiusRat) < 0 || radRat.Cmp(maxRadiusRat) > 0 {
		return 0, &ValidationError{Message: fmt.Sprintf("invalid radius_m %s: must be between %.0f and %.0f meters", strings.TrimSpace(string(radRaw)), MinRadiusM, MaxRadiusM)}
	}
	return v, nil
}

func validateSpainCoordsRat(latRat, lonRat *big.Rat, lat, lon float64) error {
	if latRat.Cmp(wgs84MinLatRat) < 0 || latRat.Cmp(wgs84MaxLatRat) > 0 || lonRat.Cmp(wgs84MinLonRat) < 0 || lonRat.Cmp(wgs84MaxLonRat) > 0 {
		return &ValidationError{Message: fmt.Sprintf("coordinates out of WGS84 range (lat=%v, lon=%v)", lat, lon)}
	}
	inLat := latRat.Cmp(spainMinLatRat) >= 0 && latRat.Cmp(spainMaxLatRat) <= 0
	inLon := lonRat.Cmp(spainMinLonRat) >= 0 && lonRat.Cmp(spainMaxLonRat) <= 0
	if inLat && inLon {
		return nil
	}
	if lonRat.Cmp(spainMinLatRat) >= 0 && lonRat.Cmp(spainMaxLatRat) <= 0 && latRat.Cmp(spainMinLonRat) >= 0 && latRat.Cmp(spainMaxLonRat) <= 0 {
		return &ValidationError{
			Message: fmt.Sprintf("coordinates (lat=%v, lon=%v) are outside Spain bounds (lat [%.1f, %.1f], lon [%.1f, %.1f]); did you swap latitude and longitude? Try --lat %v --lon %v",
				lat, lon, SpainMinLat, SpainMaxLat, SpainMinLon, SpainMaxLon, lon, lat),
		}
	}
	return &ValidationError{
		Message: fmt.Sprintf("coordinates (lat=%v, lon=%v) are outside Spain bounds (lat [%.1f, %.1f], lon [%.1f, %.1f])",
			lat, lon, SpainMinLat, SpainMaxLat, SpainMinLon, SpainMaxLon),
	}
}

// ValidateSpainCoords validates WGS84/CRS84 coordinates against Spain's bounding box,
// emitting an explicit swapped-coordinate hint when latitude and longitude appear inverted.
func ValidateSpainCoords(lat, lon float64) error {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || math.IsNaN(lon) || math.IsInf(lon, 0) {
		return &ValidationError{Message: "coordinates must be finite numbers"}
	}
	if lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return &ValidationError{Message: fmt.Sprintf("coordinates out of WGS84 range (lat=%v, lon=%v)", lat, lon)}
	}
	inLat := lat >= SpainMinLat && lat <= SpainMaxLat
	inLon := lon >= SpainMinLon && lon <= SpainMaxLon
	if inLat && inLon {
		return nil
	}
	// Detect swapped lat/lon (e.g. lat=-3.70, lon=40.41).
	if lon >= SpainMinLat && lon <= SpainMaxLat && lat >= SpainMinLon && lat <= SpainMaxLon {
		return &ValidationError{
			Message: fmt.Sprintf("coordinates (lat=%v, lon=%v) are outside Spain bounds (lat [%.1f, %.1f], lon [%.1f, %.1f]); did you swap latitude and longitude? Try --lat %v --lon %v",
				lat, lon, SpainMinLat, SpainMaxLat, SpainMinLon, SpainMaxLon, lon, lat),
		}
	}
	return &ValidationError{
		Message: fmt.Sprintf("coordinates (lat=%v, lon=%v) are outside Spain bounds (lat [%.1f, %.1f], lon [%.1f, %.1f])",
			lat, lon, SpainMinLat, SpainMaxLat, SpainMinLon, SpainMaxLon),
	}
}

func validateBBoxRats(minLonR, minLatR, maxLonR, maxLatR *big.Rat, b BBox) error {
	if minLonR.Cmp(maxLonR) >= 0 {
		return &ValidationError{Message: fmt.Sprintf("invalid bbox: min_lon (%v) must be strictly less than max_lon (%v)", b.MinLon, b.MaxLon)}
	}
	if minLatR.Cmp(maxLatR) >= 0 {
		return &ValidationError{Message: fmt.Sprintf("invalid bbox: min_lat (%v) must be strictly less than max_lat (%v)", b.MinLat, b.MaxLat)}
	}
	lonInSpain := minLonR.Cmp(spainMinLonRat) >= 0 && maxLonR.Cmp(spainMaxLonRat) <= 0
	latInSpain := minLatR.Cmp(spainMinLatRat) >= 0 && maxLatR.Cmp(spainMaxLatRat) <= 0
	if !lonInSpain || !latInSpain {
		swappedLonInSpain := minLatR.Cmp(spainMinLonRat) >= 0 && maxLatR.Cmp(spainMaxLonRat) <= 0
		swappedLatInSpain := minLonR.Cmp(spainMinLatRat) >= 0 && maxLonR.Cmp(spainMaxLatRat) <= 0
		if swappedLonInSpain && swappedLatInSpain {
			return &ValidationError{
				Message: fmt.Sprintf("bbox [%v,%v,%v,%v] is outside Spain CRS84 bounds (lon [%.1f, %.1f], lat [%.1f, %.1f]); CRS84 bbox order is minLon,minLat,maxLon,maxLat — did you swap lat and lon?",
					b.MinLon, b.MinLat, b.MaxLon, b.MaxLat, SpainMinLon, SpainMaxLon, SpainMinLat, SpainMaxLat),
			}
		}
		return &ValidationError{
			Message: fmt.Sprintf("bbox [%v,%v,%v,%v] is outside Spain CRS84 bounds (lon [%.1f, %.1f], lat [%.1f, %.1f])",
				b.MinLon, b.MinLat, b.MaxLon, b.MaxLat, SpainMinLon, SpainMaxLon, SpainMinLat, SpainMaxLat),
		}
	}
	lonSpanR := new(big.Rat).Sub(maxLonR, minLonR)
	latSpanR := new(big.Rat).Sub(maxLatR, minLatR)
	if lonSpanR.Cmp(maxBBoxSpanRat) > 0 || latSpanR.Cmp(maxBBoxSpanRat) > 0 {
		lonSpanF, _ := lonSpanR.Float64()
		latSpanF, _ := latSpanR.Float64()
		return &ValidationError{
			Message: fmt.Sprintf("bbox span (%.6f° lon x %.6f° lat) exceeds maximum safe span %.2f° x %.2f° to keep SIGPAC queries fast and bounded",
				lonSpanF, latSpanF, MaxBBoxSpanDeg, MaxBBoxSpanDeg),
		}
	}
	return nil
}

// ParseBBoxDecimals strictly parses 4 RFC 8259 decimal tokens, validates exact rational
// Spain bounds and <= 0.05° span, and verifies that the round-trip wire encoding matches.
func ParseBBoxDecimals(parts [4][]byte) (BBox, error) {
	var rats [4]*big.Rat
	var vals [4]float64
	for i, raw := range parts {
		token := bytes.TrimSpace(raw)
		rat, v, err := ParseBoundedJSONDecimal(token)
		if err != nil {
			return BBox{}, &ValidationError{Message: fmt.Sprintf("invalid bbox component %q: %s", string(raw), err.Error())}
		}
		rats[i] = rat
		vals[i] = v
	}
	b := BBox{MinLon: vals[0], MinLat: vals[1], MaxLon: vals[2], MaxLat: vals[3]}
	if err := validateBBoxRats(rats[0], rats[1], rats[2], rats[3], b); err != nil {
		return BBox{}, err
	}
	// Verify that the exact wire string produced by FormatOGC also obeys all bounds without collapsing or exceeding 0.05°.
	wireBBox, err := ValidateWireBBox(b.FormatOGC())
	if err != nil {
		return BBox{}, err
	}
	return wireBBox, nil
}

// ValidateWireBBox validates the exact comma-separated decimal wire representation sent to SIGPAC.
func ValidateWireBBox(wire string) (BBox, error) {
	parts := strings.Split(wire, ",")
	if len(parts) != 4 {
		return BBox{}, &ValidationError{Message: "invalid wire bbox format"}
	}
	var rats [4]*big.Rat
	var vals [4]float64
	for i, p := range parts {
		rat, v, err := ParseBoundedJSONDecimal([]byte(strings.TrimSpace(p)))
		if err != nil {
			return BBox{}, &ValidationError{Message: fmt.Sprintf("invalid wire bbox component: %s", err.Error())}
		}
		rats[i] = rat
		vals[i] = v
	}
	b := BBox{MinLon: vals[0], MinLat: vals[1], MaxLon: vals[2], MaxLat: vals[3]}
	if err := validateBBoxRats(rats[0], rats[1], rats[2], rats[3], b); err != nil {
		return BBox{}, err
	}
	return b, nil
}

// ValidateBBox validates a CRS84 bounding box against Spain bounds and the 0.05° span ceiling,
// verifying the exact wire decimal representation produced by FormatOGC().
func ValidateBBox(b BBox) error {
	vals := []float64{b.MinLon, b.MinLat, b.MaxLon, b.MaxLat}
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return &ValidationError{Message: "bbox coordinates must be finite numbers"}
		}
	}
	_, err := ValidateWireBBox(b.FormatOGC())
	return err
}

// ParseBBoxString strictly parses "minLon,minLat,maxLon,maxLat" using RFC 8259 decimal numbers.
func ParseBBoxString(raw string) (BBox, error) {
	if HasInvalidInputText(raw) {
		return BBox{}, &ValidationError{Message: "invalid bbox: must be valid UTF-8 without control characters"}
	}
	trimmed := strings.TrimSpace(raw)
	parts := strings.Split(trimmed, ",")
	if len(parts) != 4 {
		return BBox{}, &ValidationError{Message: fmt.Sprintf("invalid bbox %q: expected 4 comma-separated CRS84 numbers minLon,minLat,maxLon,maxLat", raw)}
	}
	return ParseBBoxDecimals([4][]byte{
		[]byte(parts[0]),
		[]byte(parts[1]),
		[]byte(parts[2]),
		[]byte(parts[3]),
	})
}

func roundCoord7(v float64) float64 {
	r := math.Round(v*1e7) / 1e7
	if r == 0 {
		return 0
	}
	return r
}

// BBoxFromPointRadius builds and validates a small CRS84 bounding box around (lat, lon) with radiusM meters.
func BBoxFromPointRadius(lat, lon, radiusM float64) (BBox, error) {
	if err := ValidateSpainCoords(lat, lon); err != nil {
		return BBox{}, err
	}
	if math.IsNaN(radiusM) || math.IsInf(radiusM, 0) || radiusM < MinRadiusM || radiusM > MaxRadiusM {
		return BBox{}, &ValidationError{Message: fmt.Sprintf("invalid radius_m %v: must be between %.0f and %.0f meters", radiusM, MinRadiusM, MaxRadiusM)}
	}
	dLat := radiusM / metersPerDegreeLat
	cosLat := math.Cos(lat * math.Pi / 180.0)
	if cosLat < 0.1 {
		cosLat = 0.1
	}
	dLon := radiusM / (metersPerDegreeLat * cosLat)
	b := BBox{
		MinLon: roundCoord7(lon - dLon),
		MinLat: roundCoord7(lat - dLat),
		MaxLon: roundCoord7(lon + dLon),
		MaxLat: roundCoord7(lat + dLat),
	}
	// Clamp slightly if a point sits right on the Spain boundary edge.
	if b.MinLon < SpainMinLon {
		b.MinLon = SpainMinLon
	}
	if b.MaxLon > SpainMaxLon {
		b.MaxLon = SpainMaxLon
	}
	if b.MinLat < SpainMinLat {
		b.MinLat = SpainMinLat
	}
	if b.MaxLat > SpainMaxLat {
		b.MaxLat = SpainMaxLat
	}
	wireBBox, err := ValidateWireBBox(b.FormatOGC())
	if err != nil {
		return BBox{}, err
	}
	return wireBBox, nil
}

// ResolveSpatialQuery validates SpatialQuery parameters pre-I/O and returns the effective BBox,
// effective limit, and QuerySummary matching the exact wire bbox.
func ResolveSpatialQuery(q SpatialQuery) (BBox, int, QuerySummary, error) {
	limit := q.Limit
	if limit == 0 {
		limit = DefaultLimit
	}
	if limit < MinLimit || limit > MaxLimit {
		return BBox{}, 0, QuerySummary{}, &ValidationError{
			Message: fmt.Sprintf("invalid limit %d: must be between %d and %d", q.Limit, MinLimit, MaxLimit),
		}
	}
	if q.Offset < 0 || q.Offset > MaxOffset {
		return BBox{}, 0, QuerySummary{}, &ValidationError{
			Message: fmt.Sprintf("invalid offset %d: must be between 0 and %d", q.Offset, MaxOffset),
		}
	}

	hasBBox := q.BBox != nil
	hasLat := q.Lat != nil
	hasLon := q.Lon != nil
	hasRadius := q.RadiusM != nil

	if hasBBox && (hasLat || hasLon || hasRadius) {
		return BBox{}, 0, QuerySummary{}, &ValidationError{Message: "cannot combine bbox with lat/lon/radius_m; use either bbox or lat+lon"}
	}
	if !hasBBox {
		if !hasLat && !hasLon {
			return BBox{}, 0, QuerySummary{}, &ValidationError{Message: "spatial query requires either bbox or lat+lon"}
		}
		if !hasLat || !hasLon {
			return BBox{}, 0, QuerySummary{}, &ValidationError{Message: "both lat and lon are required together"}
		}
		radius := DefaultRadiusM
		if hasRadius {
			radius = *q.RadiusM
		}
		bbox, err := BBoxFromPointRadius(*q.Lat, *q.Lon, radius)
		if err != nil {
			return BBox{}, 0, QuerySummary{}, err
		}
		arr := bbox.Array()
		lim := limit
		off := q.Offset
		latVal := *q.Lat
		lonVal := *q.Lon
		radVal := radius
		summary := QuerySummary{
			Mode:    "point_radius",
			Lat:     &latVal,
			Lon:     &lonVal,
			RadiusM: &radVal,
			BBox:    &arr,
			Limit:   &lim,
		}
		if off > 0 {
			summary.Offset = &off
		}
		return bbox, limit, summary, nil
	}

	wireBBox, err := ValidateWireBBox(q.BBox.FormatOGC())
	if err != nil {
		return BBox{}, 0, QuerySummary{}, err
	}
	arr := wireBBox.Array()
	lim := limit
	off := q.Offset
	summary := QuerySummary{
		Mode:  "bbox",
		BBox:  &arr,
		Limit: &lim,
	}
	if off > 0 {
		summary.Offset = &off
	}
	return wireBBox, limit, summary, nil
}

// ValidateParcelQuery validates ParcelQuery parameters pre-I/O.
func ValidateParcelQuery(q ParcelQuery) (isByID bool, bbox BBox, limit int, summary QuerySummary, err error) {
	hasID := q.DNPK != nil
	hasSpatial := q.BBox != nil || q.Lat != nil || q.Lon != nil || q.RadiusM != nil

	if hasID && hasSpatial {
		return false, BBox{}, 0, QuerySummary{}, &ValidationError{Message: "cannot combine dn_pk with spatial parameters (bbox, lat, lon, radius_m)"}
	}
	if !hasID && !hasSpatial {
		return false, BBox{}, 0, QuerySummary{}, &ValidationError{Message: "parcel lookup requires either dn_pk, bbox, or lat+lon"}
	}
	if hasID {
		if err := ValidateDNPK(*q.DNPK); err != nil {
			return false, BBox{}, 0, QuerySummary{}, err
		}
		if q.Offset != 0 {
			return false, BBox{}, 0, QuerySummary{}, &ValidationError{Message: "offset is not valid with dn_pk lookup"}
		}
		if q.Limit != 0 && q.Limit != 1 {
			return false, BBox{}, 0, QuerySummary{}, &ValidationError{Message: "limit other than 1 is not valid with dn_pk lookup"}
		}
		idVal := *q.DNPK
		one := 1
		return true, BBox{}, 1, QuerySummary{
			Mode:  "dn_pk",
			DNPK:  &idVal,
			Limit: &one,
		}, nil
	}

	bbox, limit, summary, err = ResolveSpatialQuery(q.SpatialQuery)
	if err != nil {
		return false, BBox{}, 0, QuerySummary{}, err
	}
	return false, bbox, limit, summary, nil
}

// ValidateCountQuery validates CountQuery parameters pre-I/O.
func ValidateCountQuery(q CountQuery) (layer string, isProvince bool, bbox BBox, summary QuerySummary, err error) {
	layer, err = ValidateLayer(q.Layer)
	if err != nil {
		return "", false, BBox{}, QuerySummary{}, err
	}
	hasProv := q.Province != nil
	hasSpatial := q.BBox != nil || q.Lat != nil || q.Lon != nil || q.RadiusM != nil
	if hasProv && hasSpatial {
		return "", false, BBox{}, QuerySummary{}, &ValidationError{Message: "cannot combine province with spatial parameters (bbox, lat, lon, radius_m)"}
	}
	if !hasProv && !hasSpatial {
		return "", false, BBox{}, QuerySummary{}, &ValidationError{Message: "count requires either province (1..52), bbox, or lat+lon"}
	}
	if hasProv {
		if err := ValidateProvince(*q.Province); err != nil {
			return "", false, BBox{}, QuerySummary{}, err
		}
		p := *q.Province
		return layer, true, BBox{}, QuerySummary{
			Mode:     "province",
			Province: &p,
		}, nil
	}

	sq := SpatialQuery{
		BBox:    q.BBox,
		Lat:     q.Lat,
		Lon:     q.Lon,
		RadiusM: q.RadiusM,
		Limit:   1,
	}
	bbox, _, summary, err = ResolveSpatialQuery(sq)
	if err != nil {
		return "", false, BBox{}, QuerySummary{}, err
	}
	summary.Limit = nil
	return layer, false, bbox, summary, nil
}

// formatSIGPACRef builds the canonical colon-delimited SIGPAC enclosure reference
// "provincia:municipio:agregado:zona:poligono:parcela:recinto" ONLY when all 7 integers are present.
func formatSIGPACRef(prov, mun, agr, zona, pol, parc, rec *int) string {
	if prov == nil || mun == nil || agr == nil || zona == nil || pol == nil || parc == nil || rec == nil {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d:%d:%d", *prov, *mun, *agr, *zona, *pol, *parc, *rec)
}

// checkSIGPACGeometryLocation appends a warning when valid WGS84 geometry coordinates fall outside
// expected Spain CRS84 bounds without auto-swapping or fabricating coordinates.
func checkSIGPACGeometryLocation(g *GeometrySummary, warnings *[]string) {
	if g == nil || g.BBox == nil {
		return
	}
	minLon, minLat, maxLon, maxLat := g.BBox[0], g.BBox[1], g.BBox[2], g.BBox[3]
	if minLon >= SpainMinLon && maxLon <= SpainMaxLon && minLat >= SpainMinLat && maxLat <= SpainMaxLat {
		return
	}
	if minLon >= SpainMinLat && maxLon <= SpainMaxLat && minLat >= SpainMinLon && maxLat <= SpainMaxLon {
		*warnings = append(*warnings, "geometry coordinates lie outside Spain CRS84 bounds and appear lat/lon-swapped; preserved without auto-swapping")
		return
	}
	*warnings = append(*warnings, "geometry coordinates lie outside expected Spain CRS84 bounds (lon [-20.0, 6.0], lat [26.0, 45.0])")
}

// neumaierSum implements Neumaier compensated floating-point summation for numerical stability.
type neumaierSum struct {
	sum float64
	c   float64
}

func (n *neumaierSum) add(x float64) {
	t := n.sum + x
	if math.Abs(n.sum) >= math.Abs(x) {
		n.c += (n.sum - t) + x
	} else {
		n.c += (x - t) + n.sum
	}
	n.sum = t
}

func (n *neumaierSum) total() float64 {
	return n.sum + n.c
}

type geomAccumulator struct {
	hasPoint bool
	minLon   float64
	minLat   float64
	maxLon   float64
	maxLat   float64
	count    int
}

func (g *geomAccumulator) add(lon, lat float64) {
	if !g.hasPoint {
		g.hasPoint = true
		g.minLon, g.maxLon = lon, lon
		g.minLat, g.maxLat = lat, lat
	} else {
		if lon < g.minLon {
			g.minLon = lon
		}
		if lon > g.maxLon {
			g.maxLon = lon
		}
		if lat < g.minLat {
			g.minLat = lat
		}
		if lat > g.maxLat {
			g.maxLat = lat
		}
	}
	g.count++
}

func (g *geomAccumulator) addBBox(b [4]float64) {
	if !g.hasPoint {
		g.hasPoint = true
		g.minLon, g.minLat, g.maxLon, g.maxLat = b[0], b[1], b[2], b[3]
		return
	}
	if b[0] < g.minLon {
		g.minLon = b[0]
	}
	if b[1] < g.minLat {
		g.minLat = b[1]
	}
	if b[2] > g.maxLon {
		g.maxLon = b[2]
	}
	if b[3] > g.maxLat {
		g.maxLat = b[3]
	}
}

func centroidInsideBBox(cx, cy, minLon, minLat, maxLon, maxLat float64) bool {
	if math.IsNaN(cx) || math.IsInf(cx, 0) || math.IsNaN(cy) || math.IsInf(cy, 0) {
		return false
	}
	return cx >= minLon-centroidBBoxTolerance &&
		cx <= maxLon+centroidBBoxTolerance &&
		cy >= minLat-centroidBBoxTolerance &&
		cy <= maxLat+centroidBBoxTolerance
}

type geoPosition struct {
	lon  float64
	lat  float64
	ords []float64
}

func positionsEqual(a, b geoPosition) bool {
	if len(a.ords) != len(b.ords) {
		return false
	}
	for i := range a.ords {
		if a.ords[i] != b.ords[i] {
			return false
		}
	}
	return true
}

func decodePositionFromDecoder(dec *json.Decoder, vertexBudget *int) (geoPosition, error) {
	tok, err := dec.Token()
	if err != nil {
		return geoPosition{}, errors.New("invalid GeoJSON position")
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return geoPosition{}, errors.New("GeoJSON position must be an array of numbers")
	}
	if *vertexBudget <= 0 {
		return geoPosition{}, fmt.Errorf("GeoJSON geometry exceeded %d-vertex safety limit", maxGeometryVertices)
	}
	*vertexBudget--

	var ords []float64
	for dec.More() {
		if len(ords) >= maxPositionOrdinates {
			return geoPosition{}, errors.New("GeoJSON position has too many ordinates")
		}
		var rawNum json.RawMessage
		if err := dec.Decode(&rawNum); err != nil {
			return geoPosition{}, errors.New("invalid GeoJSON position ordinate")
		}
		trimmed := trimJSONWhitespace(rawNum)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return geoPosition{}, errors.New("GeoJSON position ordinate must be a number, not null")
		}
		_, v, err := ParseBoundedJSONDecimal(trimmed)
		if err != nil {
			return geoPosition{}, fmt.Errorf("GeoJSON position ordinate invalid: %s", err.Error())
		}
		ords = append(ords, v)
	}
	endTok, err := dec.Token()
	if err != nil {
		return geoPosition{}, errors.New("unterminated GeoJSON position")
	}
	if d, ok := endTok.(json.Delim); !ok || d != ']' {
		return geoPosition{}, errors.New("unterminated GeoJSON position")
	}
	if len(ords) < 2 {
		return geoPosition{}, errors.New("GeoJSON position must contain at least [lon, lat]")
	}
	lon, lat := ords[0], ords[1]
	if lon < -180 || lon > 180 || lat < -90 || lat > 90 {
		return geoPosition{}, fmt.Errorf("GeoJSON position [%v, %v] out of WGS84 bounds", lon, lat)
	}
	return geoPosition{lon: lon, lat: lat, ords: ords}, nil
}

func decodePositionArrayFromDecoder(dec *json.Decoder, vertexBudget *int) ([]geoPosition, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("invalid GeoJSON coordinate array")
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("expected JSON array of positions")
	}
	var pts []geoPosition
	for dec.More() {
		p, err := decodePositionFromDecoder(dec, vertexBudget)
		if err != nil {
			return nil, err
		}
		pts = append(pts, p)
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, errors.New("unterminated GeoJSON coordinate array")
	}
	if d, ok := endTok.(json.Delim); !ok || d != ']' {
		return nil, errors.New("unterminated GeoJSON coordinate array")
	}
	return pts, nil
}

func decodePositionLinesFromDecoder(dec *json.Decoder, vertexBudget *int) ([][]geoPosition, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("invalid GeoJSON nested coordinate array")
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("expected JSON array of position arrays")
	}
	var lines [][]geoPosition
	for dec.More() {
		line, err := decodePositionArrayFromDecoder(dec, vertexBudget)
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, errors.New("unterminated GeoJSON nested coordinate array")
	}
	if d, ok := endTok.(json.Delim); !ok || d != ']' {
		return nil, errors.New("unterminated GeoJSON nested coordinate array")
	}
	return lines, nil
}

func decodePolygonsFromDecoder(dec *json.Decoder, vertexBudget *int) ([][][]geoPosition, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("invalid GeoJSON MultiPolygon coordinates")
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("expected JSON array of polygons")
	}
	var polys [][][]geoPosition
	for dec.More() {
		poly, err := decodePositionLinesFromDecoder(dec, vertexBudget)
		if err != nil {
			return nil, err
		}
		polys = append(polys, poly)
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, errors.New("unterminated GeoJSON MultiPolygon coordinates")
	}
	if d, ok := endTok.(json.Delim); !ok || d != ']' {
		return nil, errors.New("unterminated GeoJSON MultiPolygon coordinates")
	}
	return polys, nil
}

func ensureDecoderEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing tokens in GeoJSON coordinates")
	}
	return nil
}

func validateLinearRing(ring []geoPosition) error {
	if len(ring) < 4 {
		return errors.New("GeoJSON Polygon ring must contain at least 4 positions")
	}
	if !positionsEqual(ring[0], ring[len(ring)-1]) {
		return errors.New("GeoJSON Polygon ring must be explicitly closed (first and last positions must match)")
	}
	return nil
}

// ringMomentsShifted computes positive area and positive-area first moments relative to
// local origin (ox, oy) using Neumaier compensated summation, independent of ring winding.
func ringMomentsShifted(ring []geoPosition, ox, oy float64) (posArea, posMx, posMy float64, ok bool) {
	if len(ring) < 4 {
		return 0, 0, 0, false
	}
	var sumA2, sumMx, sumMy neumaierSum
	for i := 0; i < len(ring)-1; i++ {
		u0, v0 := ring[i].lon-ox, ring[i].lat-oy
		u1, v1 := ring[i+1].lon-ox, ring[i+1].lat-oy
		cross := u0*v1 - u1*v0
		sumA2.add(cross)
		sumMx.add((u0 + u1) * cross)
		sumMy.add((v0 + v1) * cross)
	}
	a2 := sumA2.total()
	if math.IsNaN(a2) || math.IsInf(a2, 0) || math.Abs(a2) <= 1e-18 {
		return 0, 0, 0, false
	}
	sign := 1.0
	if a2 < 0 {
		sign = -1.0
	}
	posArea = math.Abs(a2) * 0.5
	posMx = sign * sumMx.total() / 6.0
	posMy = sign * sumMy.total() / 6.0
	return posArea, posMx, posMy, true
}

// polygonNetMoments computes the net area and first moments of a Polygon (exterior ring minus
// all interior hole rings, independent of winding) relative to local origin (ox, oy).
func polygonNetMoments(rings [][]geoPosition, ox, oy float64) (netArea, netMx, netMy float64, err error) {
	if len(rings) == 0 {
		return 0, 0, 0, errors.New("empty Polygon rings")
	}
	var extAcc geomAccumulator
	for i, ring := range rings {
		if err := validateLinearRing(ring); err != nil {
			return 0, 0, 0, err
		}
		if i == 0 {
			for _, p := range ring {
				extAcc.add(p.lon, p.lat)
			}
		}
	}

	extArea, extMx, extMy, ok := ringMomentsShifted(rings[0], ox, oy)
	if !ok {
		return 0, 0, 0, errors.New("Polygon exterior ring has zero or degenerate area")
	}

	var areaSum, mxSum, mySum neumaierSum
	areaSum.add(extArea)
	mxSum.add(extMx)
	mySum.add(extMy)

	for i := 1; i < len(rings); i++ {
		hArea, hMx, hMy, ok := ringMomentsShifted(rings[i], ox, oy)
		if !ok {
			return 0, 0, 0, errors.New("Polygon interior ring has zero or degenerate area")
		}
		areaSum.add(-hArea)
		mxSum.add(-hMx)
		mySum.add(-hMy)
	}

	netArea = areaSum.total()
	netMx = mxSum.total()
	netMy = mySum.total()
	if math.IsNaN(netArea) || math.IsInf(netArea, 0) || netArea <= 1e-18 {
		return 0, 0, 0, errors.New("Polygon has zero or non-positive net area")
	}
	cx := ox + netMx/netArea
	cy := oy + netMy/netArea
	if !centroidInsideBBox(cx, cy, extAcc.minLon, extAcc.minLat, extAcc.maxLon, extAcc.maxLat) {
		return 0, 0, 0, errors.New("Polygon centroid fell outside exterior ring bounding box")
	}
	return netArea, netMx, netMy, nil
}

func lineMomentsShifted(line []geoPosition, ox, oy float64) (length, mx, my float64, ok bool) {
	if len(line) < 2 {
		return 0, 0, 0, false
	}
	var lenSum, mxSum, mySum neumaierSum
	for i := 0; i < len(line)-1; i++ {
		x0, y0 := line[i].lon, line[i].lat
		x1, y1 := line[i+1].lon, line[i+1].lat
		segLen := math.Hypot(x1-x0, y1-y0)
		if segLen > 0 {
			lenSum.add(segLen)
			mxSum.add(((x0 - ox) + (x1 - ox)) * 0.5 * segLen)
			mySum.add(((y0 - oy) + (y1 - oy)) * 0.5 * segLen)
		}
	}
	totalLen := lenSum.total()
	if math.IsNaN(totalLen) || math.IsInf(totalLen, 0) || totalLen <= 1e-18 {
		return 0, 0, 0, false
	}
	return totalLen, mxSum.total(), mySum.total(), true
}

var geometryKnownKeys = map[string]bool{
	"type":        true,
	"coordinates": true,
	"geometries":  true,
}

// SummarizeGeometry parses a GeoJSON geometry object with strict key and coordinate validation,
// computes geometry type, bounding box, area/length-weighted centroid [lon, lat], and vertex
// count, and omits raw coordinates unless includeRaw is true.
func SummarizeGeometry(raw json.RawMessage, includeRaw bool) (*GeometrySummary, error) {
	budget := maxGeometryVertices
	summary, _, _, _, err := summarizeGeometryInternal(raw, includeRaw, 0, &budget)
	return summary, err
}

func summarizeGeometryInternal(raw json.RawMessage, includeRaw bool, depth int, vertexBudget *int) (*GeometrySummary, int, float64, int, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, -1, 0, 0, nil
	}
	if trimmed[0] != '{' {
		return nil, -1, 0, 0, errors.New("GeoJSON geometry must be an object or null")
	}

	fields, err := decodeExactObject(trimmed, geometryKnownKeys)
	if err != nil {
		return nil, -1, 0, 0, fmt.Errorf("invalid GeoJSON geometry: %w", err)
	}
	rawType, okType := fields["type"]
	if !okType {
		return nil, -1, 0, 0, errors.New("GeoJSON geometry missing type")
	}
	geomType, err := decodeStrictJSONString(rawType)
	if err != nil || strings.TrimSpace(geomType) == "" {
		return nil, -1, 0, 0, errors.New("GeoJSON geometry type must be a non-empty string")
	}

	rawCoords := trimJSONWhitespace(fields["coordinates"])

	var acc geomAccumulator
	var centroid *[2]float64
	dim := -1
	measure := 0.0

	switch geomType {
	case "Point":
		if len(rawCoords) == 0 {
			return nil, -1, 0, 0, errors.New("Point geometry missing coordinates")
		}
		dec := json.NewDecoder(bytes.NewReader(rawCoords))
		pos, err := decodePositionFromDecoder(dec, vertexBudget)
		if err != nil {
			return nil, -1, 0, 0, err
		}
		if err := ensureDecoderEOF(dec); err != nil {
			return nil, -1, 0, 0, err
		}
		acc.add(pos.lon, pos.lat)
		c := [2]float64{pos.lon, pos.lat}
		centroid = &c
		dim = 0
		measure = 1.0

	case "MultiPoint":
		if len(rawCoords) == 0 {
			return nil, -1, 0, 0, errors.New("MultiPoint geometry missing coordinates")
		}
		dec := json.NewDecoder(bytes.NewReader(rawCoords))
		pts, err := decodePositionArrayFromDecoder(dec, vertexBudget)
		if err != nil {
			return nil, -1, 0, 0, err
		}
		if err := ensureDecoderEOF(dec); err != nil {
			return nil, -1, 0, 0, err
		}
		if len(pts) > 0 {
			ox, oy := pts[0].lon, pts[0].lat
			var sx, sy neumaierSum
			for _, pos := range pts {
				acc.add(pos.lon, pos.lat)
				sx.add(pos.lon - ox)
				sy.add(pos.lat - oy)
			}
			cx := ox + sx.total()/float64(len(pts))
			cy := oy + sy.total()/float64(len(pts))
			if !centroidInsideBBox(cx, cy, acc.minLon, acc.minLat, acc.maxLon, acc.maxLat) {
				return nil, -1, 0, 0, errors.New("MultiPoint centroid fell outside bounding box")
			}
			c := [2]float64{cx, cy}
			centroid = &c
			dim = 0
			measure = float64(len(pts))
		}

	case "LineString":
		if len(rawCoords) == 0 {
			return nil, -1, 0, 0, errors.New("LineString geometry missing coordinates")
		}
		dec := json.NewDecoder(bytes.NewReader(rawCoords))
		line, err := decodePositionArrayFromDecoder(dec, vertexBudget)
		if err != nil {
			return nil, -1, 0, 0, err
		}
		if err := ensureDecoderEOF(dec); err != nil {
			return nil, -1, 0, 0, err
		}
		if len(line) > 0 {
			if len(line) < 2 {
				return nil, -1, 0, 0, errors.New("LineString must contain at least 2 positions")
			}
			for _, pos := range line {
				acc.add(pos.lon, pos.lat)
			}
			ox, oy := line[0].lon, line[0].lat
			totalLen, mx, my, ok := lineMomentsShifted(line, ox, oy)
			if !ok {
				return nil, -1, 0, 0, errors.New("LineString has zero or degenerate length")
			}
			cx, cy := ox+mx/totalLen, oy+my/totalLen
			if !centroidInsideBBox(cx, cy, acc.minLon, acc.minLat, acc.maxLon, acc.maxLat) {
				return nil, -1, 0, 0, errors.New("LineString centroid fell outside bounding box")
			}
			c := [2]float64{cx, cy}
			centroid = &c
			dim = 1
			measure = totalLen
		}

	case "MultiLineString":
		if len(rawCoords) == 0 {
			return nil, -1, 0, 0, errors.New("MultiLineString geometry missing coordinates")
		}
		dec := json.NewDecoder(bytes.NewReader(rawCoords))
		lines, err := decodePositionLinesFromDecoder(dec, vertexBudget)
		if err != nil {
			return nil, -1, 0, 0, err
		}
		if err := ensureDecoderEOF(dec); err != nil {
			return nil, -1, 0, 0, err
		}
		if len(lines) > 0 {
			var hasOrigin bool
			var ox, oy float64
			var lenSum, mxSum, mySum neumaierSum
			for _, line := range lines {
				if len(line) < 2 {
					return nil, -1, 0, 0, errors.New("MultiLineString component must contain at least 2 positions")
				}
				if !hasOrigin {
					ox, oy = line[0].lon, line[0].lat
					hasOrigin = true
				}
				for _, pos := range line {
					acc.add(pos.lon, pos.lat)
				}
				l, mx, my, ok := lineMomentsShifted(line, ox, oy)
				if !ok {
					return nil, -1, 0, 0, errors.New("MultiLineString component has zero or degenerate length")
				}
				lenSum.add(l)
				mxSum.add(mx)
				mySum.add(my)
			}
			totalLen := lenSum.total()
			if totalLen <= 1e-18 {
				return nil, -1, 0, 0, errors.New("MultiLineString has zero or degenerate length")
			}
			cx, cy := ox+mxSum.total()/totalLen, oy+mySum.total()/totalLen
			if !centroidInsideBBox(cx, cy, acc.minLon, acc.minLat, acc.maxLon, acc.maxLat) {
				return nil, -1, 0, 0, errors.New("MultiLineString centroid fell outside bounding box")
			}
			c := [2]float64{cx, cy}
			centroid = &c
			dim = 1
			measure = totalLen
		}

	case "Polygon":
		if len(rawCoords) == 0 {
			return nil, -1, 0, 0, errors.New("Polygon geometry missing coordinates")
		}
		dec := json.NewDecoder(bytes.NewReader(rawCoords))
		rings, err := decodePositionLinesFromDecoder(dec, vertexBudget)
		if err != nil {
			return nil, -1, 0, 0, err
		}
		if err := ensureDecoderEOF(dec); err != nil {
			return nil, -1, 0, 0, err
		}
		if len(rings) > 0 {
			if len(rings[0]) == 0 {
				return nil, -1, 0, 0, errors.New("Polygon exterior ring must not be empty")
			}
			for _, ring := range rings {
				for _, pos := range ring {
					acc.add(pos.lon, pos.lat)
				}
			}
			ox, oy := rings[0][0].lon, rings[0][0].lat
			netArea, netMx, netMy, err := polygonNetMoments(rings, ox, oy)
			if err != nil {
				return nil, -1, 0, 0, err
			}
			cx, cy := ox+netMx/netArea, oy+netMy/netArea
			if !centroidInsideBBox(cx, cy, acc.minLon, acc.minLat, acc.maxLon, acc.maxLat) {
				return nil, -1, 0, 0, errors.New("Polygon centroid fell outside bounding box")
			}
			c := [2]float64{cx, cy}
			centroid = &c
			dim = 2
			measure = netArea
		}

	case "MultiPolygon":
		if len(rawCoords) == 0 {
			return nil, -1, 0, 0, errors.New("MultiPolygon geometry missing coordinates")
		}
		dec := json.NewDecoder(bytes.NewReader(rawCoords))
		polys, err := decodePolygonsFromDecoder(dec, vertexBudget)
		if err != nil {
			return nil, -1, 0, 0, err
		}
		if err := ensureDecoderEOF(dec); err != nil {
			return nil, -1, 0, 0, err
		}
		if len(polys) > 0 {
			var hasOrigin bool
			var ox, oy float64
			var areaSum, mxSum, mySum neumaierSum
			for _, rings := range polys {
				if len(rings) == 0 || len(rings[0]) == 0 {
					return nil, -1, 0, 0, errors.New("MultiPolygon component must not be empty")
				}
				if !hasOrigin {
					ox, oy = rings[0][0].lon, rings[0][0].lat
					hasOrigin = true
				}
				for _, ring := range rings {
					for _, pos := range ring {
						acc.add(pos.lon, pos.lat)
					}
				}
				netArea, netMx, netMy, err := polygonNetMoments(rings, ox, oy)
				if err != nil {
					return nil, -1, 0, 0, err
				}
				areaSum.add(netArea)
				mxSum.add(netMx)
				mySum.add(netMy)
			}
			totalArea := areaSum.total()
			if totalArea <= 1e-18 {
				return nil, -1, 0, 0, errors.New("MultiPolygon has zero or non-positive net area")
			}
			cx, cy := ox+mxSum.total()/totalArea, oy+mySum.total()/totalArea
			if !centroidInsideBBox(cx, cy, acc.minLon, acc.minLat, acc.maxLon, acc.maxLat) {
				return nil, -1, 0, 0, errors.New("MultiPolygon centroid fell outside bounding box")
			}
			c := [2]float64{cx, cy}
			centroid = &c
			dim = 2
			measure = totalArea
		}

	case "GeometryCollection":
		if depth >= maxGeometryCollectionDepth {
			return nil, -1, 0, 0, errors.New("GeometryCollection nesting depth exceeded")
		}
		rawGeoms := trimJSONWhitespace(fields["geometries"])
		if len(rawGeoms) == 0 || rawGeoms[0] != '[' {
			return nil, -1, 0, 0, errors.New("GeometryCollection missing required geometries array")
		}
		subItems, err := decodeBoundedArray(rawGeoms, maxGeometryCollectionItems)
		if err != nil {
			return nil, -1, 0, 0, fmt.Errorf("invalid GeometryCollection geometries: %w", err)
		}
		type weightedChild struct {
			dim     int
			measure float64
			cx      float64
			cy      float64
		}
		var weighted []weightedChild
		maxDim := -1
		totalVerts := 0
		for _, sub := range subItems {
			child, cDim, cMeas, cVerts, err := summarizeGeometryInternal(sub, false, depth+1, vertexBudget)
			if err != nil {
				return nil, -1, 0, 0, err
			}
			if child == nil {
				continue
			}
			totalVerts += cVerts
			if child.BBox != nil {
				acc.addBBox(*child.BBox)
			}
			if child.Centroid != nil && cDim >= 0 && cMeas > 0 {
				weighted = append(weighted, weightedChild{
					dim:     cDim,
					measure: cMeas,
					cx:      child.Centroid[0],
					cy:      child.Centroid[1],
				})
				if cDim > maxDim {
					maxDim = cDim
				}
			}
		}
		acc.count = totalVerts
		if maxDim >= 0 {
			var hasOrigin bool
			var ox, oy float64
			var wSum, mxSum, mySum neumaierSum
			for _, wc := range weighted {
				if wc.dim != maxDim {
					continue
				}
				if !hasOrigin {
					ox, oy = wc.cx, wc.cy
					hasOrigin = true
				}
				wSum.add(wc.measure)
				mxSum.add((wc.cx - ox) * wc.measure)
				mySum.add((wc.cy - oy) * wc.measure)
			}
			totalW := wSum.total()
			if totalW > 0 {
				cx, cy := ox+mxSum.total()/totalW, oy+mySum.total()/totalW
				if !centroidInsideBBox(cx, cy, acc.minLon, acc.minLat, acc.maxLon, acc.maxLat) {
					return nil, -1, 0, 0, errors.New("GeometryCollection centroid fell outside bounding box")
				}
				c := [2]float64{cx, cy}
				centroid = &c
				dim = maxDim
				measure = totalW
			}
		}

	default:
		return nil, -1, 0, 0, errors.New("unsupported GeoJSON geometry type")
	}

	out := &GeometrySummary{Type: geomType}
	if acc.hasPoint {
		bbox := [4]float64{acc.minLon, acc.minLat, acc.maxLon, acc.maxLat}
		out.BBox = &bbox
		if acc.count > 0 {
			vc := acc.count
			out.VertexCount = &vc
		}
		out.Centroid = centroid
	}
	if includeRaw {
		out.Raw = append(json.RawMessage(nil), trimmed...)
	}
	return out, dim, measure, acc.count, nil
}
