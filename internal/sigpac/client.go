package sigpac

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultHTTPTimeout   = 25 * time.Second
	defaultRetryDelay    = 400 * time.Millisecond
	maxRetryAfterSecs    = 5
	maxRetryAfterDelay   = time.Duration(maxRetryAfterSecs) * time.Second
	maxRetryAfterHintLen = 64
	maxRedirects         = 4
	maxResponseBytes     = 16 << 20 // 16 MiB decompressed cap
	userAgent            = "sigpac-cli/0.1 (+https://github.com/AbrahamCete/sigpac-cli)"
)

type nonRetryableError struct {
	err error
}

func (e *nonRetryableError) Error() string { return e.err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.err }

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithBaseURL overrides the upstream origin (loopback-only when coming from SIGPAC_BASE_URL).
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

// WithNowFunc overrides the current clock for deterministic Retry-After tests.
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

// ValidateLoopbackBaseURL strictly validates a SIGPAC_BASE_URL override for local testing only.
// Rejects empty/whitespace values, non-loopback hosts, Unicode lookalikes, unbracketed IPv6,
// userinfo, queries, ForceQuery, fragments, empty ports, and invalid UTF-8/controls.
// Canonicalizes scheme and loopback host to lowercase ASCII so proxy/origin checks are uniform.
func ValidateLoopbackBaseURL(raw string) (string, error) {
	if HasInvalidInputText(raw) {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL must be valid UTF-8 without control characters"}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL must not be empty"}
	}
	if strings.Contains(trimmed, "#") {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL must not contain a fragment"}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL is not a valid URL"}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL must use http or https"}
	}
	if u.User != nil {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL must not include credentials"}
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL must not include query parameters"}
	}
	if u.Fragment != "" {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL must not include a fragment"}
	}
	if u.Host == "" {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL must include a loopback host"}
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL must not contain an empty port"}
	}
	if strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL IPv6 addresses must be enclosed in brackets"}
	}
	host := u.Hostname()
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", &ValidationError{Message: "SIGPAC_BASE_URL has an invalid port"}
		}
	}
	if !isLoopbackHost(host) {
		return "", &ValidationError{Message: "SIGPAC_BASE_URL is restricted to loopback hosts (localhost, 127.0.0.1, ::1)"}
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

// Client is a hardened read-only HTTP GET client for Spain's FEGA/MAPA SIGPAC OGC API Features service.
type Client struct {
	baseURL    string
	httpClient *http.Client
	retryDelay time.Duration
	nowFunc    func() time.Time
}

// NewClient constructs a hardened read-only SIGPAC client.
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

// makeRedirectChecker enforces strict 3-tuple RFC 6454 origin parity (scheme, host, port),
// rejects credentials, and verifies that redirects preserve the approved route path and
// normalized query parameters so safety guards (bbox, filter, limit) cannot be stripped.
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
		if len(via) > 0 && via[0].URL != nil {
			initURL := via[0].URL
			if cleanRedirectPath(req.URL.Path) != cleanRedirectPath(initURL.Path) {
				return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect altered approved API route (blocked)"}}
			}
			if req.URL.Query().Encode() != initURL.Query().Encode() {
				return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect altered approved query parameters (blocked)"}}
			}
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

func cleanRedirectPath(p string) string {
	if p == "" {
		return "/"
	}
	cleaned := path.Clean(p)
	if cleaned != "/" {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned
}

func safeAddInt(a, b int) (int, bool) {
	if b > 0 && a > math.MaxInt-b {
		return 0, false
	}
	if b < 0 && a < math.MinInt-b {
		return 0, false
	}
	return a + b, true
}

func (c *Client) ogcEndpoint(pathSuffix string, params url.Values) string {
	base := strings.TrimRight(c.baseURL, "/")
	if !strings.HasSuffix(base, OGCAPIPathPrefix) {
		base += OGCAPIPathPrefix
	}
	u := base + pathSuffix
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	return u
}

// Collections lists available OGC API Features collections exposed by SIGPAC.
func (c *Client) Collections(ctx context.Context) (*CollectionsResult, error) {
	params := url.Values{}
	params.Set("f", "json")
	body, err := c.getJSON(ctx, c.ogcEndpoint("/collections", params), "sigpac_collections")
	if err != nil {
		return nil, err
	}
	return decodeCollections(body)
}

// FindParcels queries agricultural enclosures (recintos) by exact dn_pk or bounded spatial filter.
func (c *Client) FindParcels(ctx context.Context, q ParcelQuery) (*ParcelSearchResult, error) {
	isByID, bbox, limit, summary, err := ValidateParcelQuery(q)
	if err != nil {
		return nil, err
	}

	params := url.Values{}
	params.Set("f", "json")
	offset := 0
	if isByID {
		params.Set("filter", fmt.Sprintf("dn_pk=%d", *q.DNPK))
		params.Set("limit", "1")
	} else {
		bboxWire := bbox.FormatOGC()
		if _, err := ValidateWireBBox(bboxWire); err != nil {
			return nil, err
		}
		params.Set("bbox", bboxWire)
		params.Set("limit", strconv.Itoa(limit))
		if q.Offset > 0 {
			offset = q.Offset
			params.Set("offset", strconv.Itoa(q.Offset))
		}
	}

	body, err := c.getJSON(ctx, c.ogcEndpoint("/collections/"+LayerRecintos+"/items", params), "sigpac_recintos")
	if err != nil {
		return nil, err
	}
	fc, err := decodeFeatureCollection(body)
	if err != nil {
		return nil, err
	}
	if err := validateFeatureCollectionCounts(fc, LayerRecintos, limit, offset); err != nil {
		return nil, err
	}

	if isByID {
		if len(fc.Features) == 0 {
			return nil, &NotFoundError{Message: fmt.Sprintf("SIGPAC enclosure not found for dn_pk=%d", *q.DNPK)}
		}
		if len(fc.Features) != 1 {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC returned %d features for exact dn_pk=%d lookup (expected 1)", len(fc.Features), *q.DNPK)}
		}
		if fc.NumberMatched != nil && *fc.NumberMatched != 1 {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC reported numberMatched=%d for exact dn_pk=%d lookup (expected 1)", *fc.NumberMatched, *q.DNPK)}
		}
	}

	parcels := make([]ParcelFeature, 0, len(fc.Features))
	for _, f := range fc.Features {
		parcels = append(parcels, normalizeParcelFeature(f, q.IncludeGeometry))
	}

	if isByID {
		if parcels[0].DNPK == nil || *parcels[0].DNPK != *q.DNPK {
			return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC returned enclosure with missing or mismatched dn_pk for exact lookup dn_pk=%d", *q.DNPK)}
		}
	}

	var warnings []string
	truncated, truncWarn := checkTruncation(LayerRecintos, fc.NumberMatched, fc.NumberReturned, len(parcels), fc.HasNextLink)
	if truncWarn != "" {
		warnings = append(warnings, truncWarn)
	}

	return &ParcelSearchResult{
		Layer:          LayerRecintos,
		Query:          summary,
		NumberMatched:  fc.NumberMatched,
		NumberReturned: fc.NumberReturned,
		Count:          len(parcels),
		Truncated:      truncated,
		Parcels:        parcels,
		Warnings:       warnings,
		TimeStamp:      fc.TimeStamp,
		Attribution:    Attribution,
		License:        LicenseName,
	}, nil
}

// FindCrops queries declared crops (cultivo_declarado) within a validated small bounding box or point+radius.
func (c *Client) FindCrops(ctx context.Context, q SpatialQuery) (*CropSearchResult, error) {
	bbox, limit, summary, err := ResolveSpatialQuery(q)
	if err != nil {
		return nil, err
	}

	bboxWire := bbox.FormatOGC()
	if _, err := ValidateWireBBox(bboxWire); err != nil {
		return nil, err
	}
	params := url.Values{}
	params.Set("f", "json")
	params.Set("bbox", bboxWire)
	params.Set("limit", strconv.Itoa(limit))
	if q.Offset > 0 {
		params.Set("offset", strconv.Itoa(q.Offset))
	}

	body, err := c.getJSON(ctx, c.ogcEndpoint("/collections/"+LayerCultivoDeclarado+"/items", params), "sigpac_cultivo_declarado")
	if err != nil {
		return nil, err
	}
	fc, err := decodeFeatureCollection(body)
	if err != nil {
		return nil, err
	}
	if err := validateFeatureCollectionCounts(fc, LayerCultivoDeclarado, limit, q.Offset); err != nil {
		return nil, err
	}

	crops := make([]CropFeature, 0, len(fc.Features))
	for _, f := range fc.Features {
		crops = append(crops, normalizeCropFeature(f, q.IncludeGeometry))
	}

	var warnings []string
	truncated, truncWarn := checkTruncation(LayerCultivoDeclarado, fc.NumberMatched, fc.NumberReturned, len(crops), fc.HasNextLink)
	if truncWarn != "" {
		warnings = append(warnings, truncWarn)
	}

	return &CropSearchResult{
		Layer:          LayerCultivoDeclarado,
		Query:          summary,
		NumberMatched:  fc.NumberMatched,
		NumberReturned: fc.NumberReturned,
		Count:          len(crops),
		Truncated:      truncated,
		Crops:          crops,
		Warnings:       warnings,
		TimeStamp:      fc.TimeStamp,
		Attribution:    Attribution,
		License:        LicenseName,
	}, nil
}

// FindLandscape queries landscape elements (elementos_paisaje_{area,linea,punto}) within a validated small spatial window.
func (c *Client) FindLandscape(ctx context.Context, kind string, q SpatialQuery) (*LandscapeSearchResult, error) {
	normKind, layers, err := NormalizeLandscapeKind(kind)
	if err != nil {
		return nil, err
	}
	bbox, limit, summary, err := ResolveSpatialQuery(q)
	if err != nil {
		return nil, err
	}

	bboxWire := bbox.FormatOGC()
	if _, err := ValidateWireBBox(bboxWire); err != nil {
		return nil, err
	}

	elements := make([]LandscapeFeature, 0)
	perLayer := make([]LandscapeLayerCount, 0, len(layers))
	var warnings []string
	var timeStamp string
	anyTruncated := false
	allMatchedPresent := true
	allReturnedPresent := true
	matchedOverflow := false
	returnedOverflow := false
	totalMatched := 0
	totalReturned := 0

	for _, layer := range layers {
		params := url.Values{}
		params.Set("f", "json")
		params.Set("bbox", bboxWire)
		params.Set("limit", strconv.Itoa(limit))
		if q.Offset > 0 {
			params.Set("offset", strconv.Itoa(q.Offset))
		}

		body, err := c.getJSON(ctx, c.ogcEndpoint("/collections/"+layer+"/items", params), "sigpac_"+layer)
		if err != nil {
			return nil, err
		}
		fc, err := decodeFeatureCollection(body)
		if err != nil {
			return nil, err
		}
		if err := validateFeatureCollectionCounts(fc, layer, limit, q.Offset); err != nil {
			return nil, err
		}
		if timeStamp == "" && fc.TimeStamp != "" {
			timeStamp = fc.TimeStamp
		}

		for _, f := range fc.Features {
			elements = append(elements, normalizeLandscapeFeature(layer, f, q.IncludeGeometry))
		}

		trunc, truncWarn := checkTruncation(layer, fc.NumberMatched, fc.NumberReturned, len(fc.Features), fc.HasNextLink)
		if trunc {
			anyTruncated = true
		}
		if truncWarn != "" {
			warnings = append(warnings, truncWarn)
		}

		if fc.NumberMatched != nil {
			if sum, ok := safeAddInt(totalMatched, *fc.NumberMatched); ok {
				totalMatched = sum
			} else {
				allMatchedPresent = false
				matchedOverflow = true
			}
		} else {
			allMatchedPresent = false
		}
		if fc.NumberReturned != nil {
			if sum, ok := safeAddInt(totalReturned, *fc.NumberReturned); ok {
				totalReturned = sum
			} else {
				allReturnedPresent = false
				returnedOverflow = true
			}
		} else {
			allReturnedPresent = false
		}

		perLayer = append(perLayer, LandscapeLayerCount{
			Layer:          layer,
			Kind:           landscapeKindForLayer(layer),
			NumberMatched:  fc.NumberMatched,
			NumberReturned: fc.NumberReturned,
			Count:          len(fc.Features),
			Truncated:      trunc,
		})
	}
	if matchedOverflow {
		warnings = append(warnings, "aggregate number_matched across landscape layers overflowed integer range and was omitted (inspect per_layer counts)")
	}
	if returnedOverflow {
		warnings = append(warnings, "aggregate number_returned across landscape layers overflowed integer range and was omitted (inspect per_layer counts)")
	}

	var aggMatched, aggReturned *int
	if allMatchedPresent && len(layers) > 0 {
		m := totalMatched
		aggMatched = &m
	}
	if allReturnedPresent && len(layers) > 0 {
		r := totalReturned
		aggReturned = &r
	}

	res := &LandscapeSearchResult{
		Kind:           normKind,
		Layers:         layers,
		Query:          summary,
		NumberMatched:  aggMatched,
		NumberReturned: aggReturned,
		Count:          len(elements),
		Truncated:      anyTruncated,
		Elements:       elements,
		Warnings:       warnings,
		TimeStamp:      timeStamp,
		Attribution:    Attribution,
		License:        LicenseName,
	}
	if len(layers) > 1 {
		res.PerLayer = perLayer
	}
	return res, nil
}

// CountFeatures fetches the upstream feature count (numberMatched) for one layer using either
// a single INE province code (1..52) or a validated small spatial bbox/point+radius.
func (c *Client) CountFeatures(ctx context.Context, q CountQuery) (*CountResult, error) {
	layer, isProvince, bbox, summary, err := ValidateCountQuery(q)
	if err != nil {
		return nil, err
	}

	params := url.Values{}
	params.Set("f", "json")
	params.Set("limit", "1")
	if isProvince {
		params.Set("filter", fmt.Sprintf("provincia=%d", *q.Province))
	} else {
		bboxWire := bbox.FormatOGC()
		if _, err := ValidateWireBBox(bboxWire); err != nil {
			return nil, err
		}
		params.Set("bbox", bboxWire)
	}

	body, err := c.getJSON(ctx, c.ogcEndpoint("/collections/"+layer+"/items", params), "sigpac_count_"+layer)
	if err != nil {
		return nil, err
	}
	fc, err := decodeFeatureCollection(body)
	if err != nil {
		return nil, err
	}
	if err := validateFeatureCollectionCounts(fc, layer, 1, 0); err != nil {
		return nil, err
	}

	if isProvince && len(fc.Features) > 0 && fc.Features[0].Properties != nil {
		if rawProv, ok := fc.Features[0].Properties["provincia"]; ok {
			tp := trimJSONWhitespace(rawProv)
			if len(tp) > 0 && !bytes.Equal(tp, []byte("null")) {
				gotProv, perr := ParseExactJSONInt64(tp)
				if perr != nil || gotProv != int64(*q.Province) {
					return nil, &UpstreamError{Message: fmt.Sprintf("SIGPAC %s count sample returned conflicting province (expected %d)", layer, *q.Province)}
				}
			}
		}
	}

	var warnings []string
	if fc.NumberMatched == nil {
		if fc.HasNextLink {
			warnings = append(warnings, fmt.Sprintf("upstream %s response omitted numberMatched (count is unknown), but advertised a rel=next continuation link beyond the %d-feature sample", layer, len(fc.Features)))
		} else {
			warnings = append(warnings, fmt.Sprintf("upstream %s response omitted numberMatched; total count is unknown (count queries request at most 1 sample feature)", layer))
		}
	} else if *fc.NumberMatched > len(fc.Features) {
		warnings = append(warnings, fmt.Sprintf("count query on %s sampled %d of %d matched features (limit=1 sample only; number_matched=%d is the total matched count)", layer, len(fc.Features), *fc.NumberMatched, *fc.NumberMatched))
	}

	return &CountResult{
		Layer:          layer,
		Query:          summary,
		NumberMatched:  fc.NumberMatched,
		NumberReturned: fc.NumberReturned,
		TimeStamp:      fc.TimeStamp,
		Warnings:       warnings,
		Attribution:    Attribution,
		License:        LicenseName,
	}, nil
}

func (c *Client) getJSON(ctx context.Context, endpoint, routeLabel string) ([]byte, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultHTTPTimeout)
		defer cancel()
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
	req.Header.Set("Accept", "application/geo+json, application/json")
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
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, 0, context.DeadlineExceeded
		}
		return nil, 0, &UpstreamError{Message: fmt.Sprintf("network error fetching %s", routeLabel)}
	}
	defer resp.Body.Close()

	// Classify 403/429 immediately at headers without reading body or retrying.
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		raHint, _, _ := parseRetryAfterHeaders(resp.Header.Values("Retry-After"), c.nowFunc())
		return nil, -1, &nonRetryableError{err: &UpstreamError{
			StatusCode: resp.StatusCode,
			Blocked:    true,
			RetryAfter: raHint,
			Message:    fmt.Sprintf("SIGPAC blocked or rate-limited %s (HTTP %d)", routeLabel, resp.StatusCode),
		}}
	}

	if resp.StatusCode == http.StatusNotFound {
		return nil, -1, &nonRetryableError{err: &NotFoundError{
			Message: fmt.Sprintf("SIGPAC resource not found on %s (HTTP 404)", routeLabel),
		}}
	}

	if resp.StatusCode == http.StatusServiceUnavailable {
		raHint, wait, ok := parseRetryAfterHeaders(resp.Header.Values("Retry-After"), c.nowFunc())
		if !ok {
			return nil, -1, &nonRetryableError{err: &UpstreamError{
				StatusCode: resp.StatusCode,
				RetryAfter: raHint,
				Message:    fmt.Sprintf("SIGPAC service unavailable on %s (HTTP 503)", routeLabel),
			}}
		}
		return nil, wait, &UpstreamError{
			StatusCode: resp.StatusCode,
			RetryAfter: raHint,
			Message:    fmt.Sprintf("SIGPAC service unavailable on %s (HTTP 503)", routeLabel),
		}
	}

	if resp.StatusCode == http.StatusInternalServerError || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
		return nil, -1, &nonRetryableError{err: &UpstreamError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("SIGPAC upstream server error on %s (HTTP %d)", routeLabel, resp.StatusCode),
		}}
	}

	if resp.StatusCode != http.StatusOK {
		return nil, -1, &nonRetryableError{err: &UpstreamError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("SIGPAC returned unexpected HTTP %d on %s", resp.StatusCode, routeLabel),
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
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("SIGPAC response for %s exceeded %d-byte safety limit", routeLabel, maxResponseBytes)}}
	}
	if !utf8.Valid(body) {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("SIGPAC response for %s contained invalid UTF-8", routeLabel)}}
	}

	trimmed := trimJSONWhitespace(body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("SIGPAC response for %s was not valid JSON", routeLabel)}}
	}
	if HasUnpairedSurrogateEscape(trimmed) {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("SIGPAC response for %s contained unpaired UTF-16 surrogate escape", routeLabel)}}
	}
	return trimmed, 0, nil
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

// parseRetryAfterHeaders inspects all Retry-After header values per RFC 9110 §10.2.3.
// Fails closed on multiple/conflicting headers or invalid/oversized values.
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
