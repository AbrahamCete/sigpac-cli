package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AbrahamCete/sigpac-cli/internal/sigpac"
)

const defaultCommandTimeout = 25 * time.Second

// App encapsulates CLI dependencies for testable execution.
type App struct {
	Version string
	Client  *sigpac.Client
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	RunMCP  func(ctx context.Context, client *sigpac.Client, in io.Reader, out io.Writer) error
}

// Run executes the CLI command and returns a stable exit code (0/1/2/3).
func (a *App) Run(ctx context.Context, args []string) int {
	if a.Client == nil {
		a.Client = sigpac.NewClient()
	}
	if a.Version == "" {
		a.Version = "dev"
	}

	if len(args) == 0 {
		if err := writeUsageContext(ctx, a.Stdout); err != nil {
			return writeError(a.Stderr, false, err)
		}
		return ExitOK
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "-h", "--help":
		if len(rest) > 0 {
			return writeError(a.Stderr, EffectiveHumanFlag(rest), &sigpac.ValidationError{Message: fmt.Sprintf("unexpected argument %q for %s", rest[0], cmd)})
		}
		if err := writeUsageContext(ctx, a.Stdout); err != nil {
			return writeError(a.Stderr, false, err)
		}
		return ExitOK
	case "help":
		return a.runHelp(ctx, rest)
	case "version", "--version":
		return a.runVersion(ctx, rest)
	case "collections":
		return a.runCollections(ctx, rest)
	case "parcel":
		return a.runParcel(ctx, rest)
	case "crops":
		return a.runCrops(ctx, rest)
	case "landscape":
		return a.runLandscape(ctx, rest)
	case "count":
		return a.runCount(ctx, rest)
	case "mcp":
		return a.runMCP(ctx, rest)
	default:
		return writeError(a.Stderr, EffectiveHumanFlag(args), &sigpac.ValidationError{Message: fmt.Sprintf("unknown command %q (run 'sigpac help' for usage)", cmd)})
	}
}

func (a *App) runHelp(ctx context.Context, args []string) int {
	if len(args) == 0 {
		if err := writeUsageContext(ctx, a.Stdout); err != nil {
			return writeError(a.Stderr, false, err)
		}
		return ExitOK
	}
	if len(args) > 1 {
		return writeError(a.Stderr, EffectiveHumanFlag(args), &sigpac.ValidationError{Message: "help accepts at most one command name"})
	}
	if strings.HasPrefix(args[0], "-") {
		return writeError(a.Stderr, EffectiveHumanFlag(args), &sigpac.ValidationError{Message: fmt.Sprintf("unknown flag %q for help", args[0])})
	}
	text, ok := commandHelpText(args[0])
	if !ok {
		return writeError(a.Stderr, false, &sigpac.ValidationError{Message: fmt.Sprintf("unknown help topic %q", args[0])})
	}
	if err := writeBytesContext(ctx, a.Stdout, []byte(text)); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runVersion(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("version")
	var human bool
	fs.BoolVar(&human, "human", false, "human-readable output")
	pos, err := parseFlags(fs, args, map[string]bool{"--human": true, "-human": true}, nil, nil)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: fmt.Sprintf("unexpected argument %q", pos[0])})
	}
	if human {
		line := fmt.Sprintf("sigpac-cli %s\n", sanitizeText(a.Version))
		if err := writeBytesContext(ctx, a.Stdout, []byte(line)); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSONContext(ctx, a.Stdout, map[string]string{"name": "sigpac-cli", "version": a.Version}); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runMCP(ctx context.Context, args []string) int {
	if len(args) > 0 {
		return writeError(a.Stderr, EffectiveHumanFlag(args), &sigpac.ValidationError{Message: fmt.Sprintf("mcp does not accept arguments (got %q)", args[0])})
	}
	if a.RunMCP == nil {
		return writeError(a.Stderr, false, fmt.Errorf("MCP server runner is not configured"))
	}
	if err := a.RunMCP(ctx, a.Client, a.Stdin, a.Stdout); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runCollections(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("collections")
	var (
		human   bool
		timeout time.Duration
	)
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	pos, err := parseFlags(fs, args,
		map[string]bool{"--human": true, "-human": true},
		map[string]bool{"--timeout": true, "-timeout": true},
		nil,
	)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: fmt.Sprintf("collections does not accept positional arguments (got %q)", pos[0])})
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.Collections(reqCtx)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderCollectionsHumanContext(ctx, a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSONContext(ctx, a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runParcel(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("parcel")
	var (
		dnPKStr     string
		bboxStr     string
		latStr      string
		lonStr      string
		radiusStr   string
		limitStr    string
		offsetStr   string
		includeGeom bool
		human       bool
		timeout     time.Duration
	)
	fs.StringVar(&dnPKStr, "dn-pk", "", "exact SIGPAC enclosure primary key (dn_pk)")
	fs.StringVar(&bboxStr, "bbox", "", "CRS84 bounding box minLon,minLat,maxLon,maxLat (max 0.05° x 0.05°)")
	fs.StringVar(&latStr, "lat", "", "latitude in WGS84 degrees (Spain: 26.0..45.0)")
	fs.StringVar(&lonStr, "lon", "", "longitude in WGS84 degrees (Spain: -20.0..6.0)")
	fs.StringVar(&radiusStr, "radius-m", "", "search radius in meters around lat/lon (default 100, max 1000)")
	fs.StringVar(&limitStr, "limit", "", "maximum features to return (1..100, default 10)")
	fs.StringVar(&offsetStr, "offset", "", "pagination offset (0..10000)")
	fs.BoolVar(&includeGeom, "include-geometry", false, "include raw GeoJSON geometry coordinates in output")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{
		"--human": true, "-human": true,
		"--include-geometry": true, "-include-geometry": true,
	}
	valFlags := map[string]bool{
		"--dn-pk": true, "-dn-pk": true,
		"--bbox": true, "-bbox": true,
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
		"--radius-m": true, "-radius-m": true,
		"--limit": true, "-limit": true,
		"--offset": true, "-offset": true,
		"--timeout": true, "-timeout": true,
	}
	signedFlags := map[string]bool{
		"--bbox": true, "-bbox": true,
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
	}

	pos, err := parseFlags(fs, args, boolFlags, valFlags, signedFlags)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: fmt.Sprintf("parcel does not accept positional arguments (got %q)", pos[0])})
	}
	if includeGeom && human {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: "--include-geometry is only supported in JSON output mode (cannot be combined with --human)"})
	}

	var q sigpac.ParcelQuery
	q.IncludeGeometry = includeGeom
	if dnPKStr != "" {
		v, err := parseStrictBase10Int64(dnPKStr, "dn-pk")
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		q.DNPK = &v
	}
	sq, err := buildSpatialQuery(bboxStr, latStr, lonStr, radiusStr, limitStr, offsetStr, includeGeom)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	q.SpatialQuery = sq

	if _, _, _, _, err := sigpac.ValidateParcelQuery(q); err != nil {
		return writeError(a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.FindParcels(reqCtx, q)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderParcelsHumanContext(ctx, a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSONContext(ctx, a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runCrops(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("crops")
	var (
		bboxStr     string
		latStr      string
		lonStr      string
		radiusStr   string
		limitStr    string
		offsetStr   string
		includeGeom bool
		human       bool
		timeout     time.Duration
	)
	fs.StringVar(&bboxStr, "bbox", "", "CRS84 bounding box minLon,minLat,maxLon,maxLat (max 0.05° x 0.05°)")
	fs.StringVar(&latStr, "lat", "", "latitude in WGS84 degrees (Spain: 26.0..45.0)")
	fs.StringVar(&lonStr, "lon", "", "longitude in WGS84 degrees (Spain: -20.0..6.0)")
	fs.StringVar(&radiusStr, "radius-m", "", "search radius in meters around lat/lon (default 100, max 1000)")
	fs.StringVar(&limitStr, "limit", "", "maximum features to return (1..100, default 10)")
	fs.StringVar(&offsetStr, "offset", "", "pagination offset (0..10000)")
	fs.BoolVar(&includeGeom, "include-geometry", false, "include raw GeoJSON geometry coordinates in output")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{
		"--human": true, "-human": true,
		"--include-geometry": true, "-include-geometry": true,
	}
	valFlags := map[string]bool{
		"--bbox": true, "-bbox": true,
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
		"--radius-m": true, "-radius-m": true,
		"--limit": true, "-limit": true,
		"--offset": true, "-offset": true,
		"--timeout": true, "-timeout": true,
	}
	signedFlags := map[string]bool{
		"--bbox": true, "-bbox": true,
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
	}

	pos, err := parseFlags(fs, args, boolFlags, valFlags, signedFlags)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: fmt.Sprintf("crops does not accept positional arguments (got %q)", pos[0])})
	}
	if includeGeom && human {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: "--include-geometry is only supported in JSON output mode (cannot be combined with --human)"})
	}

	sq, err := buildSpatialQuery(bboxStr, latStr, lonStr, radiusStr, limitStr, offsetStr, includeGeom)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if _, _, _, err := sigpac.ResolveSpatialQuery(sq); err != nil {
		return writeError(a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.FindCrops(reqCtx, sq)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderCropsHumanContext(ctx, a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSONContext(ctx, a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runLandscape(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("landscape")
	var (
		kind        string
		bboxStr     string
		latStr      string
		lonStr      string
		radiusStr   string
		limitStr    string
		offsetStr   string
		includeGeom bool
		human       bool
		timeout     time.Duration
	)
	fs.StringVar(&kind, "kind", "all", "landscape geometry kind: area, linea, punto, or all")
	fs.StringVar(&bboxStr, "bbox", "", "CRS84 bounding box minLon,minLat,maxLon,maxLat (max 0.05° x 0.05°)")
	fs.StringVar(&latStr, "lat", "", "latitude in WGS84 degrees (Spain: 26.0..45.0)")
	fs.StringVar(&lonStr, "lon", "", "longitude in WGS84 degrees (Spain: -20.0..6.0)")
	fs.StringVar(&radiusStr, "radius-m", "", "search radius in meters around lat/lon (default 100, max 1000)")
	fs.StringVar(&limitStr, "limit", "", "maximum features per layer (1..100, default 10)")
	fs.StringVar(&offsetStr, "offset", "", "pagination offset (0..10000)")
	fs.BoolVar(&includeGeom, "include-geometry", false, "include raw GeoJSON geometry coordinates in output")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{
		"--human": true, "-human": true,
		"--include-geometry": true, "-include-geometry": true,
	}
	valFlags := map[string]bool{
		"--kind": true, "-kind": true,
		"--bbox": true, "-bbox": true,
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
		"--radius-m": true, "-radius-m": true,
		"--limit": true, "-limit": true,
		"--offset": true, "-offset": true,
		"--timeout": true, "-timeout": true,
	}
	signedFlags := map[string]bool{
		"--bbox": true, "-bbox": true,
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
	}

	pos, err := parseFlags(fs, args, boolFlags, valFlags, signedFlags)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: fmt.Sprintf("landscape does not accept positional arguments (got %q)", pos[0])})
	}
	if includeGeom && human {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: "--include-geometry is only supported in JSON output mode (cannot be combined with --human)"})
	}
	if _, _, err := sigpac.NormalizeLandscapeKind(kind); err != nil {
		return writeError(a.Stderr, human, err)
	}

	sq, err := buildSpatialQuery(bboxStr, latStr, lonStr, radiusStr, limitStr, offsetStr, includeGeom)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if _, _, _, err := sigpac.ResolveSpatialQuery(sq); err != nil {
		return writeError(a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.FindLandscape(reqCtx, kind, sq)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderLandscapeHumanContext(ctx, a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSONContext(ctx, a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runCount(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("count")
	var (
		layer     string
		provStr   string
		bboxStr   string
		latStr    string
		lonStr    string
		radiusStr string
		human     bool
		timeout   time.Duration
	)
	fs.StringVar(&layer, "layer", "", "SIGPAC layer: recintos, cultivo_declarado, elementos_paisaje_area, elementos_paisaje_linea, elementos_paisaje_punto")
	fs.StringVar(&provStr, "province", "", "Spanish INE province code (1..52, e.g. 28 for Madrid)")
	fs.StringVar(&bboxStr, "bbox", "", "CRS84 bounding box minLon,minLat,maxLon,maxLat (max 0.05° x 0.05°)")
	fs.StringVar(&latStr, "lat", "", "latitude in WGS84 degrees (Spain: 26.0..45.0)")
	fs.StringVar(&lonStr, "lon", "", "longitude in WGS84 degrees (Spain: -20.0..6.0)")
	fs.StringVar(&radiusStr, "radius-m", "", "search radius in meters around lat/lon (default 100, max 1000)")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{"--human": true, "-human": true}
	valFlags := map[string]bool{
		"--layer": true, "-layer": true,
		"--province": true, "-province": true,
		"--bbox": true, "-bbox": true,
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
		"--radius-m": true, "-radius-m": true,
		"--timeout": true, "-timeout": true,
	}
	signedFlags := map[string]bool{
		"--bbox": true, "-bbox": true,
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
	}

	pos, err := parseFlags(fs, args, boolFlags, valFlags, signedFlags)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: fmt.Sprintf("count does not accept positional arguments (got %q)", pos[0])})
	}
	if layer == "" {
		return writeError(a.Stderr, human, &sigpac.ValidationError{Message: "--layer is required"})
	}

	q := sigpac.CountQuery{Layer: layer}
	if provStr != "" {
		p, err := parseStrictProvince(provStr)
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		q.Province = &p
	}
	if bboxStr != "" {
		b, err := sigpac.ParseBBoxString(bboxStr)
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		q.BBox = &b
	}
	if latStr != "" && lonStr != "" {
		lat, lon, err := parseStrictSpainCoords(latStr, lonStr)
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		q.Lat = &lat
		q.Lon = &lon
	} else {
		if latStr != "" {
			v, err := parseStrictDecimal(latStr, "lat")
			if err != nil {
				return writeError(a.Stderr, human, err)
			}
			q.Lat = &v
		}
		if lonStr != "" {
			v, err := parseStrictDecimal(lonStr, "lon")
			if err != nil {
				return writeError(a.Stderr, human, err)
			}
			q.Lon = &v
		}
	}
	if radiusStr != "" {
		v, err := parseStrictRadius(radiusStr)
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		q.RadiusM = &v
	}

	if _, _, _, _, err := sigpac.ValidateCountQuery(q); err != nil {
		return writeError(a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.CountFeatures(reqCtx, q)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderCountHumanContext(ctx, a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSONContext(ctx, a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func buildSpatialQuery(bboxStr, latStr, lonStr, radiusStr, limitStr, offsetStr string, includeGeom bool) (sigpac.SpatialQuery, error) {
	var q sigpac.SpatialQuery
	q.IncludeGeometry = includeGeom
	if bboxStr != "" {
		b, err := sigpac.ParseBBoxString(bboxStr)
		if err != nil {
			return q, err
		}
		q.BBox = &b
	}
	if latStr != "" && lonStr != "" {
		lat, lon, err := parseStrictSpainCoords(latStr, lonStr)
		if err != nil {
			return q, err
		}
		q.Lat = &lat
		q.Lon = &lon
	} else {
		if latStr != "" {
			v, err := parseStrictDecimal(latStr, "lat")
			if err != nil {
				return q, err
			}
			q.Lat = &v
		}
		if lonStr != "" {
			v, err := parseStrictDecimal(lonStr, "lon")
			if err != nil {
				return q, err
			}
			q.Lon = &v
		}
	}
	if radiusStr != "" {
		v, err := parseStrictRadius(radiusStr)
		if err != nil {
			return q, err
		}
		q.RadiusM = &v
	}
	if limitStr != "" {
		v, err := parseStrictBase10Int(limitStr, "limit")
		if err != nil {
			return q, err
		}
		if v < sigpac.MinLimit || v > sigpac.MaxLimit {
			return q, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --limit %d: must be between %d and %d", v, sigpac.MinLimit, sigpac.MaxLimit)}
		}
		q.Limit = v
	}
	if offsetStr != "" {
		v, err := parseStrictBase10Int(offsetStr, "offset")
		if err != nil {
			return q, err
		}
		q.Offset = v
	}
	return q, nil
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseStrictBase10Int parses a strict base-10 integer (rejecting leading zeros like 010/08,
// hex 0x10, underscores, plus prefixes, and whitespace/control characters).
func parseStrictBase10Int(raw, flagName string) (int, error) {
	v, err := parseStrictBase10Int64(raw, flagName)
	if err != nil {
		return 0, err
	}
	if v < -2147483648 || v > 2147483647 {
		return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --%s %q: integer out of range", flagName, raw)}
	}
	return int(v), nil
}

func parseStrictBase10Int64(raw, flagName string) (int64, error) {
	if sigpac.HasInvalidInputText(raw) {
		return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --%s: contains invalid UTF-8 or control characters", flagName)}
	}
	if raw == "" {
		return 0, &sigpac.ValidationError{Message: fmt.Sprintf("--%s must not be empty", flagName)}
	}
	start := 0
	if raw[0] == '-' {
		start = 1
		if len(raw) == 1 {
			return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --%s %q: expected base-10 integer", flagName, raw)}
		}
	}
	digits := raw[start:]
	if len(digits) > 1 && digits[0] == '0' {
		return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --%s %q: leading zeros are not allowed (base-10 integer expected)", flagName, raw)}
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --%s %q: expected base-10 integer", flagName, raw)}
		}
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --%s %q: integer out of range", flagName, raw)}
	}
	return v, nil
}

// parseStrictProvince accepts Spanish INE province codes 1..52 or zero-padded 01..09 (strictly 1-2 ASCII digits).
func parseStrictProvince(raw string) (int, error) {
	if sigpac.HasInvalidInputText(raw) {
		return 0, &sigpac.ValidationError{Message: "invalid --province: contains invalid UTF-8 or control characters"}
	}
	if len(raw) < 1 || len(raw) > 2 {
		return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --province %q: expected Spanish INE province code 1..52 (or 01..09)", raw)}
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --province %q: expected Spanish INE province code 1..52", raw)}
		}
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --province %q: expected integer 1..52", raw)}
	}
	if err := sigpac.ValidateProvince(v); err != nil {
		return 0, err
	}
	return v, nil
}

func parseStrictDecimal(raw, flagName string) (float64, error) {
	if sigpac.HasInvalidInputText(raw) {
		return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --%s: contains invalid UTF-8 or control characters", flagName)}
	}
	v, err := sigpac.ParseExactJSONFloat64([]byte(strings.TrimSpace(raw)))
	if err != nil {
		return 0, &sigpac.ValidationError{Message: fmt.Sprintf("invalid --%s %q: %s", flagName, raw, err.Error())}
	}
	return v, nil
}

func parseStrictSpainCoords(latRaw, lonRaw string) (float64, float64, error) {
	if sigpac.HasInvalidInputText(latRaw) {
		return 0, 0, &sigpac.ValidationError{Message: "invalid --lat: contains invalid UTF-8 or control characters"}
	}
	if sigpac.HasInvalidInputText(lonRaw) {
		return 0, 0, &sigpac.ValidationError{Message: "invalid --lon: contains invalid UTF-8 or control characters"}
	}
	return sigpac.ValidateSpainCoordDecimals([]byte(strings.TrimSpace(latRaw)), []byte(strings.TrimSpace(lonRaw)))
}

func parseStrictRadius(raw string) (float64, error) {
	if sigpac.HasInvalidInputText(raw) {
		return 0, &sigpac.ValidationError{Message: "invalid --radius-m: contains invalid UTF-8 or control characters"}
	}
	return sigpac.ValidateRadiusDecimal([]byte(strings.TrimSpace(raw)))
}

// EffectiveHumanFlag mirrors Go's flag bool parsing (strconv.ParseBool, respecting "--")
// so parse-error and early-env-error formatting match success formatting identically.
func EffectiveHumanFlag(args []string) bool {
	human := false
	for _, tok := range args {
		if tok == "--" {
			break
		}
		if tok == "--human" || tok == "-human" {
			human = true
			continue
		}
		if strings.HasPrefix(tok, "--human=") || strings.HasPrefix(tok, "-human=") {
			idx := strings.IndexByte(tok, '=')
			if v, err := strconv.ParseBool(tok[idx+1:]); err == nil {
				human = v
			}
		}
	}
	return human
}

func canonicalFlagName(tok string) string {
	return "--" + strings.TrimLeft(tok, "-")
}

func isNegativeNumericToken(s string) bool {
	return len(s) >= 2 && s[0] == '-' && s[1] >= '0' && s[1] <= '9'
}

// parseFlags allows flags and positional arguments in any order, strictly enforces "--",
// rejects duplicate singleton flags across spelling aliases (-flag / --flag), rejects empty/whitespace
// and invalid UTF-8/control values on EVERY value-flag occurrence, and permits negative numeric values
// (e.g. -3.7038) on signed-numeric flags like --lon/--lat/--bbox.
func parseFlags(fs *flag.FlagSet, args []string, boolFlags, valFlags, signedValFlags map[string]bool) ([]string, error) {
	var flagArgs []string
	var posArgs []string
	seen := make(map[string]bool)

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			posArgs = append(posArgs, tok)
			continue
		}
		if tok == "-h" || tok == "--help" {
			return nil, &sigpac.ValidationError{Message: fmt.Sprintf("run 'sigpac help %s' for command usage", fs.Name())}
		}
		if eq := strings.IndexByte(tok, '='); eq >= 0 {
			name := tok[:eq]
			val := tok[eq+1:]
			if valFlags[name] {
				canon := canonicalFlagName(name)
				if seen[canon] {
					return nil, &sigpac.ValidationError{Message: fmt.Sprintf("duplicate flag %s", canon)}
				}
				seen[canon] = true
				if !utf8.ValidString(val) || sigpac.HasInvalidInputText(val) {
					return nil, &sigpac.ValidationError{Message: fmt.Sprintf("%s contains invalid UTF-8 or control characters", canon)}
				}
				if strings.TrimSpace(val) == "" {
					return nil, &sigpac.ValidationError{Message: fmt.Sprintf("%s must not be empty", canon)}
				}
				flagArgs = append(flagArgs, tok)
				continue
			}
			if boolFlags[name] {
				canon := canonicalFlagName(name)
				if seen[canon] {
					return nil, &sigpac.ValidationError{Message: fmt.Sprintf("duplicate flag %s", canon)}
				}
				seen[canon] = true
				flagArgs = append(flagArgs, tok)
				continue
			}
			return nil, &sigpac.ValidationError{Message: fmt.Sprintf("unknown flag %q", name)}
		}
		if boolFlags[tok] {
			canon := canonicalFlagName(tok)
			if seen[canon] {
				return nil, &sigpac.ValidationError{Message: fmt.Sprintf("duplicate flag %s", canon)}
			}
			seen[canon] = true
			flagArgs = append(flagArgs, tok)
			continue
		}
		if valFlags[tok] {
			canon := canonicalFlagName(tok)
			if seen[canon] {
				return nil, &sigpac.ValidationError{Message: fmt.Sprintf("duplicate flag %s", canon)}
			}
			seen[canon] = true
			if i+1 >= len(args) {
				return nil, &sigpac.ValidationError{Message: fmt.Sprintf("flag %s requires a value", tok)}
			}
			next := args[i+1]
			allowNeg := signedValFlags != nil && signedValFlags[tok] && isNegativeNumericToken(next)
			if !allowNeg && (next == "--" || (strings.HasPrefix(next, "-") && next != "-")) {
				return nil, &sigpac.ValidationError{Message: fmt.Sprintf("flag %s requires a value (got option %q; pass %s=%s for a literal leading dash)", tok, next, tok, next)}
			}
			if !utf8.ValidString(next) || sigpac.HasInvalidInputText(next) {
				return nil, &sigpac.ValidationError{Message: fmt.Sprintf("%s contains invalid UTF-8 or control characters", canon)}
			}
			if strings.TrimSpace(next) == "" {
				return nil, &sigpac.ValidationError{Message: fmt.Sprintf("%s must not be empty", canon)}
			}
			flagArgs = append(flagArgs, tok+"="+next)
			i++
			continue
		}
		return nil, &sigpac.ValidationError{Message: fmt.Sprintf("unknown flag %q", tok)}
	}

	if err := fs.Parse(flagArgs); err != nil {
		return nil, &sigpac.ValidationError{Message: err.Error()}
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}

func writeUsageContext(ctx context.Context, w io.Writer) error {
	const usage = `sigpac — Spain FEGA/MAPA SIGPAC OGC API Features CLI & read-only stdio MCP server

Usage:
  sigpac <command> [flags]

Commands:
  collections                     List available SIGPAC OGC API Features collections
  parcel                          Query agricultural enclosures (recintos) by --dn-pk, --bbox, or --lat/--lon
  crops                           Query declared crops (cultivo_declarado) by --bbox or --lat/--lon
  landscape                       Query landscape elements (area, linea, punto, or all) by --bbox or --lat/--lon
  count                           Count features in one SIGPAC layer by --province (1..52) or small spatial window
  mcp                             Run read-only JSON-RPC 2.0 MCP server over stdio
  version                         Print CLI version
  help [command]                  Show general or per-command help (plain text)

Common flags:
  --human                         Terminal-safe human output (default: JSON for data commands and version; help is text, mcp is JSON-RPC stdio)
  --timeout <duration>            Request timeout (default: 25s)

Exit codes:
  0  Success
  1  Upstream, network, rate-limit (403/429), malformed response, or stdout write error
  2  Invalid arguments, coordinates outside Spain, excessive bbox/radius, or invalid SIGPAC_BASE_URL
  3  Requested dn_pk enclosure or resource not found
`
	return writeBytesContext(ctx, w, []byte(usage))
}

func commandHelpText(cmd string) (string, bool) {
	switch cmd {
	case "collections":
		return "Usage: sigpac collections [--human] [--timeout 25s]\n" +
			"List OGC API Features collections published by FEGA/MAPA SIGPAC (CC-BY 4.0).\n", true
	case "parcel":
		return "Usage:\n" +
			"  sigpac parcel --dn-pk <id> [--include-geometry | --human] [--timeout 25s]\n" +
			"  sigpac parcel (--bbox <minLon,minLat,maxLon,maxLat> | --lat <deg> --lon <deg> [--radius-m 100])\n" +
			"                [--limit 10] [--offset 0] [--include-geometry | --human] [--timeout 25s]\n" +
			"Query agricultural enclosures from the 'recintos' collection.\n" +
			"Mode restrictions: --dn-pk is an exact lookup (--offset is disallowed; --limit must be omitted or 1).\n" +
			"Spatial guards: Spain bounds lat [26.0, 45.0], lon [-20.0, 6.0]; radius 1..1000 m; max bbox span 0.05° x 0.05°.\n" +
			"Output: raw GeoJSON coordinates are omitted by default (compact type, centroid, bbox returned). --include-geometry is JSON-only and cannot be combined with --human.\n", true
	case "crops":
		return "Usage: sigpac crops (--bbox <minLon,minLat,maxLon,maxLat> | --lat <deg> --lon <deg> [--radius-m 100])\n" +
			"       [--limit 10] [--offset 0] [--include-geometry | --human] [--timeout 25s]\n" +
			"Query declared crops from the 'cultivo_declarado' collection within a validated small spatial area.\n" +
			"Output: --include-geometry is JSON-only and cannot be combined with --human.\n", true
	case "landscape":
		return "Usage: sigpac landscape (--bbox <minLon,minLat,maxLon,maxLat> | --lat <deg> --lon <deg> [--radius-m 100])\n" +
			"       [--kind area|linea|punto|all] [--limit 10] [--offset 0] [--include-geometry | --human] [--timeout 25s]\n" +
			"Query landscape elements from elementos_paisaje_area, elementos_paisaje_linea, and/or elementos_paisaje_punto.\n" +
			"Output: --include-geometry is JSON-only and cannot be combined with --human.\n", true
	case "count":
		return "Usage: sigpac count --layer <layer> (--province <1..52> | --bbox <minLon,minLat,maxLon,maxLat> | --lat <deg> --lon <deg> [--radius-m 100])\n" +
			"       [--human] [--timeout 25s]\n" +
			"Layers: recintos, cultivo_declarado, elementos_paisaje_area, elementos_paisaje_linea, elementos_paisaje_punto.\n" +
			"Note: --province uses single-province CQL filtering (fast on recintos and landscape layers; cultivo_declarado may time out upstream — prefer spatial bbox/point for cultivo_declarado).\n", true
	case "mcp":
		return "Usage: sigpac mcp\nRun the strictly read-only JSON-RPC 2.0 MCP server over stdin/stdout.\n", true
	case "version":
		return "Usage: sigpac version [--human]\nPrint the CLI version (JSON by default, plain text with --human).\n", true
	case "help":
		return "Usage: sigpac help [command]\nShow general usage or detailed help for one command (collections, parcel, crops, landscape, count, mcp, version, help).\n", true
	default:
		return "", false
	}
}
