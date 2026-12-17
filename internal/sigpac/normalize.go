package sigpac

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	metersPerDegreeLat = 111320.0
	bboxSpanEpsilon    = 1e-9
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

// ValidateBBox validates a CRS84 bounding box against Spain bounds and the 0.05° span ceiling.
func ValidateBBox(b BBox) error {
	vals := []float64{b.MinLon, b.MinLat, b.MaxLon, b.MaxLat}
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return &ValidationError{Message: "bbox coordinates must be finite numbers"}
		}
	}
	if b.MinLon >= b.MaxLon {
		return &ValidationError{Message: fmt.Sprintf("invalid bbox: min_lon (%v) must be strictly less than max_lon (%v)", b.MinLon, b.MaxLon)}
	}
	if b.MinLat >= b.MaxLat {
		return &ValidationError{Message: fmt.Sprintf("invalid bbox: min_lat (%v) must be strictly less than max_lat (%v)", b.MinLat, b.MaxLat)}
	}
	// Detect swapped lat/lon ordering in bbox (e.g. minLat,minLon,maxLat,maxLon).
	lonInSpain := b.MinLon >= SpainMinLon && b.MaxLon <= SpainMaxLon
	latInSpain := b.MinLat >= SpainMinLat && b.MaxLat <= SpainMaxLat
	if !lonInSpain || !latInSpain {
		swappedLonInSpain := b.MinLat >= SpainMinLon && b.MaxLat <= SpainMaxLon
		swappedLatInSpain := b.MinLon >= SpainMinLat && b.MaxLon <= SpainMaxLat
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
	lonSpan := b.MaxLon - b.MinLon
	latSpan := b.MaxLat - b.MinLat
	if lonSpan > MaxBBoxSpanDeg+bboxSpanEpsilon || latSpan > MaxBBoxSpanDeg+bboxSpanEpsilon {
		return &ValidationError{
			Message: fmt.Sprintf("bbox span (%.5f° lon x %.5f° lat) exceeds maximum safe span %.2f° x %.2f° to keep SIGPAC queries fast and bounded",
				lonSpan, latSpan, MaxBBoxSpanDeg, MaxBBoxSpanDeg),
		}
	}
	return nil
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
	var vals [4]float64
	for i, p := range parts {
		token := strings.TrimSpace(p)
		v, err := ParseExactJSONFloat64([]byte(token))
		if err != nil {
			return BBox{}, &ValidationError{Message: fmt.Sprintf("invalid bbox component %q: %s", p, err.Error())}
		}
		vals[i] = v
	}
	b := BBox{MinLon: vals[0], MinLat: vals[1], MaxLon: vals[2], MaxLat: vals[3]}
	if err := ValidateBBox(b); err != nil {
		return BBox{}, err
	}
	return b, nil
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
		MinLon: lon - dLon,
		MinLat: lat - dLat,
		MaxLon: lon + dLon,
		MaxLat: lat + dLat,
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
	if err := ValidateBBox(b); err != nil {
		return BBox{}, err
	}
	return b, nil
}

// ResolveSpatialQuery validates SpatialQuery parameters pre-I/O and returns the effective BBox,
// effective limit, effective radius (if point mode), and QuerySummary.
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

	if err := ValidateBBox(*q.BBox); err != nil {
		return BBox{}, 0, QuerySummary{}, err
	}
	arr := q.BBox.Array()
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
	return *q.BBox, limit, summary, nil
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

type geomAccumulator struct {
	hasPoint bool
	minLon   float64
	minLat   float64
	maxLon   float64
	maxLat   float64
	count    int
	sumLon   float64
	sumLat   float64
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
	g.sumLon += lon
	g.sumLat += lat
}

func validatePos(pos []float64) (float64, float64, error) {
	if len(pos) < 2 {
		return 0, 0, fmt.Errorf("GeoJSON position must contain at least [lon, lat]")
	}
	lon, lat := pos[0], pos[1]
	if math.IsNaN(lon) || math.IsInf(lon, 0) || math.IsNaN(lat) || math.IsInf(lat, 0) {
		return 0, 0, fmt.Errorf("GeoJSON position contains non-finite coordinate")
	}
	if lon < -180 || lon > 180 || lat < -90 || lat > 90 {
		return 0, 0, fmt.Errorf("GeoJSON position [%v, %v] out of WGS84 bounds", lon, lat)
	}
	return lon, lat, nil
}

func ringAreaCentroid(ring [][]float64) (area float64, cx float64, cy float64, ok bool) {
	if len(ring) < 3 {
		return 0, 0, 0, false
	}
	var sumA, sumX, sumY float64
	for i := 0; i < len(ring)-1; i++ {
		x0, y0 := ring[i][0], ring[i][1]
		x1, y1 := ring[i+1][0], ring[i+1][1]
		cross := x0*y1 - x1*y0
		sumA += cross
		sumX += (x0 + x1) * cross
		sumY += (y0 + y1) * cross
	}
	// Close ring if not explicitly closed.
	last := ring[len(ring)-1]
	first := ring[0]
	if last[0] != first[0] || last[1] != first[1] {
		cross := last[0]*first[1] - first[0]*last[1]
		sumA += cross
		sumX += (last[0] + first[0]) * cross
		sumY += (last[1] + first[1]) * cross
	}
	if math.Abs(sumA) < 1e-18 {
		return 0, 0, 0, false
	}
	area = math.Abs(sumA) * 0.5
	cx = sumX / (3.0 * sumA)
	cy = sumY / (3.0 * sumA)
	return area, cx, cy, true
}

func lineLengthCentroid(line [][]float64) (length float64, cx float64, cy float64, ok bool) {
	if len(line) < 2 {
		return 0, 0, 0, false
	}
	var totalLen, sumX, sumY float64
	for i := 0; i < len(line)-1; i++ {
		x0, y0 := line[i][0], line[i][1]
		x1, y1 := line[i+1][0], line[i+1][1]
		dx, dy := x1-x0, y1-y0
		segLen := math.Hypot(dx, dy)
		if segLen > 0 {
			totalLen += segLen
			sumX += ((x0 + x1) * 0.5) * segLen
			sumY += ((y0 + y1) * 0.5) * segLen
		}
	}
	if totalLen <= 1e-18 {
		return 0, 0, 0, false
	}
	return totalLen, sumX / totalLen, sumY / totalLen, true
}

// SummarizeGeometry parses a GeoJSON geometry object, validates coordinates, computes
// geometry type, bounding box, centroid [lon, lat], and vertex count, and omits raw
// coordinates unless includeRaw is true.
func SummarizeGeometry(raw json.RawMessage, includeRaw bool) (*GeometrySummary, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("GeoJSON geometry must be an object or null")
	}

	var g struct {
		Type        string            `json:"type"`
		Coordinates json.RawMessage   `json:"coordinates"`
		Geometries  []json.RawMessage `json:"geometries"`
	}
	if err := json.Unmarshal(trimmed, &g); err != nil {
		return nil, fmt.Errorf("invalid GeoJSON geometry: %w", err)
	}
	if strings.TrimSpace(g.Type) == "" {
		return nil, fmt.Errorf("GeoJSON geometry missing type")
	}

	var acc geomAccumulator
	var centroid *[2]float64

	switch g.Type {
	case "Point":
		var pos []float64
		if err := json.Unmarshal(g.Coordinates, &pos); err != nil {
			return nil, fmt.Errorf("invalid Point coordinates: %w", err)
		}
		lon, lat, err := validatePos(pos)
		if err != nil {
			return nil, err
		}
		acc.add(lon, lat)
		c := [2]float64{lon, lat}
		centroid = &c

	case "MultiPoint":
		var pts [][]float64
		if err := json.Unmarshal(g.Coordinates, &pts); err != nil {
			return nil, fmt.Errorf("invalid MultiPoint coordinates: %w", err)
		}
		for _, pos := range pts {
			lon, lat, err := validatePos(pos)
			if err != nil {
				return nil, err
			}
			acc.add(lon, lat)
		}

	case "LineString":
		var line [][]float64
		if err := json.Unmarshal(g.Coordinates, &line); err != nil {
			return nil, fmt.Errorf("invalid LineString coordinates: %w", err)
		}
		for _, pos := range line {
			lon, lat, err := validatePos(pos)
			if err != nil {
				return nil, err
			}
			acc.add(lon, lat)
		}
		if _, cx, cy, ok := lineLengthCentroid(line); ok {
			c := [2]float64{cx, cy}
			centroid = &c
		}

	case "MultiLineString":
		var lines [][][]float64
		if err := json.Unmarshal(g.Coordinates, &lines); err != nil {
			return nil, fmt.Errorf("invalid MultiLineString coordinates: %w", err)
		}
		var totalLen, sumX, sumY float64
		for _, line := range lines {
			for _, pos := range line {
				lon, lat, err := validatePos(pos)
				if err != nil {
					return nil, err
				}
				acc.add(lon, lat)
			}
			if l, cx, cy, ok := lineLengthCentroid(line); ok {
				totalLen += l
				sumX += cx * l
				sumY += cy * l
			}
		}
		if totalLen > 0 {
			c := [2]float64{sumX / totalLen, sumY / totalLen}
			centroid = &c
		}

	case "Polygon":
		var rings [][][]float64
		if err := json.Unmarshal(g.Coordinates, &rings); err != nil {
			return nil, fmt.Errorf("invalid Polygon coordinates: %w", err)
		}
		for _, ring := range rings {
			for _, pos := range ring {
				lon, lat, err := validatePos(pos)
				if err != nil {
					return nil, err
				}
				acc.add(lon, lat)
			}
		}
		if len(rings) > 0 {
			if _, cx, cy, ok := ringAreaCentroid(rings[0]); ok {
				c := [2]float64{cx, cy}
				centroid = &c
			}
		}

	case "MultiPolygon":
		var polys [][][][]float64
		if err := json.Unmarshal(g.Coordinates, &polys); err != nil {
			return nil, fmt.Errorf("invalid MultiPolygon coordinates: %w", err)
		}
		var totalArea, sumX, sumY float64
		for _, rings := range polys {
			for _, ring := range rings {
				for _, pos := range ring {
					lon, lat, err := validatePos(pos)
					if err != nil {
						return nil, err
					}
					acc.add(lon, lat)
				}
			}
			if len(rings) > 0 {
				if a, cx, cy, ok := ringAreaCentroid(rings[0]); ok {
					totalArea += a
					sumX += cx * a
					sumY += cy * a
				}
			}
		}
		if totalArea > 0 {
			c := [2]float64{sumX / totalArea, sumY / totalArea}
			centroid = &c
		}

	case "GeometryCollection":
		var sumCX, sumCY float64
		var cCount int
		for _, sub := range g.Geometries {
			child, err := SummarizeGeometry(sub, false)
			if err != nil {
				return nil, err
			}
			if child == nil {
				continue
			}
			if child.BBox != nil {
				acc.add(child.BBox[0], child.BBox[1])
				acc.add(child.BBox[2], child.BBox[3])
			}
			if child.Centroid != nil {
				sumCX += child.Centroid[0]
				sumCY += child.Centroid[1]
				cCount++
			}
		}
		if cCount > 0 {
			c := [2]float64{sumCX / float64(cCount), sumCY / float64(cCount)}
			centroid = &c
		}

	default:
		return nil, fmt.Errorf("unsupported GeoJSON geometry type %q", g.Type)
	}

	out := &GeometrySummary{Type: g.Type}
	if acc.hasPoint {
		bbox := [4]float64{acc.minLon, acc.minLat, acc.maxLon, acc.maxLat}
		out.BBox = &bbox
		if g.Type != "GeometryCollection" {
			vc := acc.count
			out.VertexCount = &vc
		}
		if centroid == nil {
			c := [2]float64{acc.sumLon / float64(acc.count), acc.sumLat / float64(acc.count)}
			centroid = &c
		}
		out.Centroid = centroid
	}
	if includeRaw {
		out.Raw = append(json.RawMessage(nil), trimmed...)
	}
	return out, nil
}
