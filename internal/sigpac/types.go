package sigpac

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
)

const (
	// DefaultBaseURL is the official FEGA/MAPA SIGPAC OGC API Features origin.
	DefaultBaseURL = "https://sigpac-hubcloud.es"

	// OGCAPIPathPrefix is the OGC API Features base path on sigpac-hubcloud.es.
	OGCAPIPathPrefix = "/ogcapi"

	// Attribution is the mandatory CC-BY 4.0 FEGA/MAPA source attribution.
	Attribution = "FEGA / MAPA — SIGPAC OGC API Features (https://sigpac-hubcloud.es/ogcapi), CC-BY 4.0"

	// LicenseName is the upstream dataset license declared in /ogcapi/openapi.
	LicenseName = "CC-BY 4.0"

	// LicenseURL is the upstream dataset license URL declared in /ogcapi/openapi.
	LicenseURL = "https://creativecommons.org/licenses/by/4.0/"

	// LayerRecintos is the SIGPAC agricultural enclosures collection (~71.14M features).
	LayerRecintos = "recintos"
	// LayerCultivoDeclarado is the SIGPAC declared crops collection (~17.79M features).
	LayerCultivoDeclarado = "cultivo_declarado"
	// LayerLandscapeArea is the SIGPAC area landscape elements collection (~527k features).
	LayerLandscapeArea = "elementos_paisaje_area"
	// LayerLandscapeLine is the SIGPAC linear landscape elements collection (~3.54M features).
	LayerLandscapeLine = "elementos_paisaje_linea"
	// LayerLandscapePoint is the SIGPAC point landscape elements collection (~13.6k features).
	LayerLandscapePoint = "elementos_paisaje_punto"

	// Spain geographic bounds (includes Peninsula, Balearic Islands, Canary Islands, Ceuta, Melilla).
	SpainMinLat = 26.0
	SpainMaxLat = 45.0
	SpainMinLon = -20.0
	SpainMaxLon = 6.0

	// Spatial safety guards to prevent slow upstream queries and huge GeoJSON responses.
	DefaultRadiusM = 100.0
	MinRadiusM     = 1.0
	MaxRadiusM     = 1000.0
	MaxBBoxSpanDeg = 0.05

	// Pagination and INE province bounds.
	DefaultLimit = 10
	MinLimit     = 1
	MaxLimit     = 100
	MaxOffset    = 10000
	MinProvince  = 1
	MaxProvince  = 52
)

// ValidLayers lists all 5 supported SIGPAC OGC API Features collections.
var ValidLayers = []string{
	LayerRecintos,
	LayerCultivoDeclarado,
	LayerLandscapeArea,
	LayerLandscapeLine,
	LayerLandscapePoint,
}

// ValidLandscapeKinds lists canonical landscape element filter values.
var ValidLandscapeKinds = []string{"area", "linea", "punto", "all"}

// BBox represents a CRS84 (WGS84 longitude-first) bounding box.
type BBox struct {
	MinLon float64 `json:"min_lon"`
	MinLat float64 `json:"min_lat"`
	MaxLon float64 `json:"max_lon"`
	MaxLat float64 `json:"max_lat"`
}

// Array returns [minLon, minLat, maxLon, maxLat].
func (b BBox) Array() [4]float64 {
	return [4]float64{b.MinLon, b.MinLat, b.MaxLon, b.MaxLat}
}

// FormatOGC formats the bounding box in OGC API CRS84 order: minLon,minLat,maxLon,maxLat
// using round-trip-safe fixed-point decimal notation so wire coordinates match validated values.
func (b BBox) FormatOGC() string {
	return fmt.Sprintf("%s,%s,%s,%s",
		formatCoordDecimal(b.MinLon),
		formatCoordDecimal(b.MinLat),
		formatCoordDecimal(b.MaxLon),
		formatCoordDecimal(b.MaxLat),
	)
}

func formatCoordDecimal(v float64) string {
	if v == 0 {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// SpatialQuery specifies spatial lookup parameters for parcels, crops, or landscape elements.
type SpatialQuery struct {
	BBox            *BBox
	Lat             *float64
	Lon             *float64
	RadiusM         *float64
	Limit           int
	Offset          int
	IncludeGeometry bool
}

// ParcelQuery specifies either an exact dn_pk lookup or a spatial lookup on recintos.
type ParcelQuery struct {
	DNPK *int64
	SpatialQuery
}

// CountQuery specifies a safe bounded feature count on one SIGPAC collection.
type CountQuery struct {
	Layer    string
	BBox     *BBox
	Lat      *float64
	Lon      *float64
	RadiusM  *float64
	Province *int
}

// QuerySummary documents the normalized query parameters sent upstream.
type QuerySummary struct {
	Mode     string      `json:"mode"`
	DNPK     *int64      `json:"dn_pk,omitempty"`
	Province *int        `json:"province,omitempty"`
	Lat      *float64    `json:"lat,omitempty"`
	Lon      *float64    `json:"lon,omitempty"`
	RadiusM  *float64    `json:"radius_m,omitempty"`
	BBox     *[4]float64 `json:"bbox,omitempty"`
	Limit    *int        `json:"limit,omitempty"`
	Offset   *int        `json:"offset,omitempty"`
}

// CollectionSummary describes one OGC API Features collection exposed by SIGPAC.
type CollectionSummary struct {
	ID               string       `json:"id"`
	Title            string       `json:"title,omitempty"`
	Description      string       `json:"description,omitempty"`
	Keywords         []string     `json:"keywords,omitempty"`
	SpatialBBox      [][]float64  `json:"spatial_bbox,omitempty"`
	SpatialCRS       string       `json:"spatial_crs,omitempty"`
	TemporalInterval [][2]*string `json:"temporal_interval,omitempty"`
}

// CollectionsResult is the normalized output of GET /ogcapi/collections?f=json.
type CollectionsResult struct {
	Count       int                 `json:"count"`
	Collections []CollectionSummary `json:"collections"`
	Attribution string              `json:"attribution"`
	License     string              `json:"license"`
	LicenseURL  string              `json:"license_url"`
}

// GeometrySummary provides compact geometry metadata without dumping polygon coordinate arrays by default.
type GeometrySummary struct {
	Type        string          `json:"type"`
	Centroid    *[2]float64     `json:"centroid,omitempty"`
	BBox        *[4]float64     `json:"bbox,omitempty"`
	VertexCount *int            `json:"vertex_count,omitempty"`
	Raw         json.RawMessage `json:"raw,omitempty"`
}

// ParcelFeature represents one normalized SIGPAC agricultural enclosure (recintos).
type ParcelFeature struct {
	ID             string           `json:"id,omitempty"`
	DNPK           *int64           `json:"dn_pk,omitempty"`
	Provincia      *int             `json:"provincia,omitempty"`
	Municipio      *int             `json:"municipio,omitempty"`
	Agregado       *int             `json:"agregado,omitempty"`
	Zona           *int             `json:"zona,omitempty"`
	Poligono       *int             `json:"poligono,omitempty"`
	Parcela        *int             `json:"parcela,omitempty"`
	Recinto        *int             `json:"recinto,omitempty"`
	SIGPACRef      string           `json:"sigpac_ref,omitempty"`
	UsoSIGPAC      string           `json:"uso_sigpac,omitempty"`
	DNSurface      *float64         `json:"dn_surface,omitempty"`
	PendienteMedia *float64         `json:"pendiente_media,omitempty"`
	Altitud        *float64         `json:"altitud,omitempty"`
	CoefRegadio    *float64         `json:"coef_regadio,omitempty"`
	Admisibilidad  *float64         `json:"admisibilidad,omitempty"`
	Incidencias    string           `json:"incidencias,omitempty"`
	Geometry       *GeometrySummary `json:"geometry,omitempty"`
	Warnings       []string         `json:"warnings,omitempty"`
}

// ParcelSearchResult is the normalized response for recintos lookups.
type ParcelSearchResult struct {
	Layer          string          `json:"layer"`
	Query          QuerySummary    `json:"query"`
	NumberMatched  *int            `json:"number_matched,omitempty"`
	NumberReturned *int            `json:"number_returned,omitempty"`
	Count          int             `json:"count"`
	Truncated      bool            `json:"truncated"`
	Parcels        []ParcelFeature `json:"parcels"`
	Warnings       []string        `json:"warnings,omitempty"`
	TimeStamp      string          `json:"timestamp,omitempty"`
	Attribution    string          `json:"attribution"`
	License        string          `json:"license"`
}

// CropFeature represents one normalized SIGPAC declared crop (cultivo_declarado).
type CropFeature struct {
	ID                string           `json:"id,omitempty"`
	DNPK              *int64           `json:"dn_pk,omitempty"`
	DNOID             *int64           `json:"dn_oid,omitempty"`
	LDRecinto         *int64           `json:"ld_recinto,omitempty"`
	Provincia         *int             `json:"provincia,omitempty"`
	Municipio         *int             `json:"municipio,omitempty"`
	Agregado          *int             `json:"agregado,omitempty"`
	Zona              *int             `json:"zona,omitempty"`
	Poligono          *int             `json:"poligono,omitempty"`
	Parcela           *int             `json:"parcela,omitempty"`
	Recinto           *int             `json:"recinto,omitempty"`
	SIGPACRef         string           `json:"sigpac_ref,omitempty"`
	ExpAno            *int             `json:"exp_ano,omitempty"`
	ExpCA             *int             `json:"exp_ca,omitempty"`
	ExpProvincia      *int             `json:"exp_provincia,omitempty"`
	ExpNum            string           `json:"exp_num,omitempty"`
	ParcProducto      *int             `json:"parc_producto,omitempty"`
	ParcSistExp       string           `json:"parc_sistexp,omitempty"`
	ParcSupCult       *int64           `json:"parc_supcult,omitempty"`
	ParcSIE           string           `json:"parc_sie,omitempty"`
	ParcAyudaSol      string           `json:"parc_ayudasol,omitempty"`
	PDRRec            string           `json:"pdr_rec,omitempty"`
	CultSecunProducto *int             `json:"cultsecun_producto,omitempty"`
	CultSecunAyudaSol string           `json:"cultsecun_ayudasol,omitempty"`
	ParcIndCultApro   *int             `json:"parc_indcultapro,omitempty"`
	TipoAprovecha     string           `json:"tipo_aprovecha,omitempty"`
	DNSurface         *float64         `json:"dn_surface,omitempty"`
	DNPerimeter       *float64         `json:"dn_perimeter,omitempty"`
	Geometry          *GeometrySummary `json:"geometry,omitempty"`
	Warnings          []string         `json:"warnings,omitempty"`
}

// CropSearchResult is the normalized response for cultivo_declarado lookups.
type CropSearchResult struct {
	Layer          string        `json:"layer"`
	Query          QuerySummary  `json:"query"`
	NumberMatched  *int          `json:"number_matched,omitempty"`
	NumberReturned *int          `json:"number_returned,omitempty"`
	Count          int           `json:"count"`
	Truncated      bool          `json:"truncated"`
	Crops          []CropFeature `json:"crops"`
	Warnings       []string      `json:"warnings,omitempty"`
	TimeStamp      string        `json:"timestamp,omitempty"`
	Attribution    string        `json:"attribution"`
	License        string        `json:"license"`
}

// LandscapeFeature represents one normalized SIGPAC landscape element (area, line, or point).
type LandscapeFeature struct {
	Layer        string           `json:"layer"`
	Kind         string           `json:"kind"`
	ID           string           `json:"id,omitempty"`
	DNPK         *int64           `json:"dn_pk,omitempty"`
	DNOID        *int64           `json:"dn_oid,omitempty"`
	Provincia    *int             `json:"provincia,omitempty"`
	Municipio    *int             `json:"municipio,omitempty"`
	TipoElemento string           `json:"tipo_elemento,omitempty"`
	DNSurface    *float64         `json:"dn_surface,omitempty"`
	DNPerimeter  *float64         `json:"dn_perimeter,omitempty"`
	MotivoCambio *int             `json:"motivo_cambio,omitempty"`
	Situacion    *int             `json:"situacion,omitempty"`
	Geometry     *GeometrySummary `json:"geometry,omitempty"`
	Warnings     []string         `json:"warnings,omitempty"`
}

// LandscapeLayerCount holds exact upstream counts per queried landscape layer.
type LandscapeLayerCount struct {
	Layer          string `json:"layer"`
	Kind           string `json:"kind"`
	NumberMatched  *int   `json:"number_matched,omitempty"`
	NumberReturned *int   `json:"number_returned,omitempty"`
	Count          int    `json:"count"`
	Truncated      bool   `json:"truncated"`
}

// LandscapeSearchResult is the normalized response for landscape element lookups.
type LandscapeSearchResult struct {
	Kind           string                `json:"kind"`
	Layers         []string              `json:"layers"`
	Query          QuerySummary          `json:"query"`
	NumberMatched  *int                  `json:"number_matched,omitempty"`
	NumberReturned *int                  `json:"number_returned,omitempty"`
	Count          int                   `json:"count"`
	Truncated      bool                  `json:"truncated"`
	PerLayer       []LandscapeLayerCount `json:"per_layer,omitempty"`
	Elements       []LandscapeFeature    `json:"elements"`
	Warnings       []string              `json:"warnings,omitempty"`
	TimeStamp      string                `json:"timestamp,omitempty"`
	Attribution    string                `json:"attribution"`
	License        string                `json:"license"`
}

// CountResult is the normalized response for bounded feature counts.
type CountResult struct {
	Layer          string       `json:"layer"`
	Query          QuerySummary `json:"query"`
	NumberMatched  *int         `json:"number_matched,omitempty"`
	NumberReturned *int         `json:"number_returned,omitempty"`
	TimeStamp      string       `json:"timestamp,omitempty"`
	Warnings       []string     `json:"warnings,omitempty"`
	Attribution    string       `json:"attribution"`
	License        string       `json:"license"`
}

// ValidationError signals invalid caller arguments (CLI exit 2, MCP -32602).
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

// NotFoundError signals that SIGPAC returned no record for an explicit key or resource (CLI exit 3).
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

// ParseExactJSONFloat64 validates strict RFC 8259 JSON number grammar and parses a bounded finite float64.
func ParseExactJSONFloat64(trimmed []byte) (float64, error) {
	_, v, err := ParseBoundedJSONDecimal(trimmed)
	return v, err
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
